package download

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMaxFileSems = 1000 // per-file 信号量默认上限
	// defaultMaxHTTP200Body 限制 CDN 忽略 Range 返回 200 时允许缓冲的最大 body。
	// 超过该上限直接失败，避免为一个小 Range 请求把整个大文件读进内存（B-11）。
	defaultMaxHTTP200Body = 64 << 20 // 64 MiB
)

// semRef 是 per-file 信号量的引用计数包装。
// refs > 0 表示仍有 FetchRange 持有该信号量（包括已获取但尚未 acquire 的情况），
// CleanupFileSems 只删除 refs==0 且 channel 为空的条目，避免并发下为同一 fsID 产生第二个
// 信号量而突破 per-file 并发上限（B-14）。
type semRef struct {
	sem  chan struct{}
	refs atomic.Int32
}

// Scheduler 下载调度器。per-file sem + 全局 QPS + Range GET。
type Scheduler struct {
	globalSem    chan struct{}
	fileSems     sync.Map          // fsID → *semRef
	extraHeaders map[string]string // 每次请求附加的 header（如 Cookie）
	curlTimeout  time.Duration     // curl 单次下载超时
	shutdownCtx  context.Context   // 全局 shutdown context，Shutdown() 取消后所有 curl 立即退出
	shutdownFn   context.CancelFunc
	// 活跃 curl 进程追踪：Shutdown() 时直接 kill，不等 ctx 传播
	activeMu   sync.Mutex
	activeCmds map[*exec.Cmd]struct{}
	// 活跃 fetch 记录（路径/范围/起始时间）：用于 status 监控与卡死检测
	fetchMu     sync.Mutex
	fetchStats  map[string]*fetchStat // requestID → 元信息
	maxFileSems int
	// fileSems 清理互斥：CleanupFileSems 可能被 getFileSem 与后台定时任务并发调用，需串行化。
	cleanupMu  sync.Mutex
	perFileCap int          // 单文件最大并发 Range 数（默认1=串行；>1=并行，由 SetPerFileCap 开启）
	semCount   atomic.Int64 // 当前 fileSems 中活跃条目计数
	reqCounter atomic.Uint64
	// maxHTTP200Body 200 fallback 允许接受的最大 body；0 表示使用默认值。
	maxHTTP200Body int64
}

// fetchStat 记录单次 Range GET 的运行时信息，供状态监控与卡死检测使用。
type fetchStat struct {
	Path    string
	FsID    int64
	Off     int64
	Length  int64
	Started time.Time
}

// NewScheduler 创建调度器。maxParallel 控制全局最大并发。
func NewScheduler(maxParallel int, _ time.Duration, curlTimeout time.Duration) *Scheduler {
	if maxParallel <= 0 {
		maxParallel = 10
	}
	if curlTimeout <= 0 {
		curlTimeout = 60 * time.Second
	}
	sCtx, sFn := context.WithCancel(context.Background())
	return &Scheduler{
		globalSem:      make(chan struct{}, maxParallel),
		curlTimeout:    curlTimeout,
		perFileCap:     1, // 默认串行，需 SetPerFileCap(>1) 显式开启单文件并行
		shutdownCtx:    sCtx,
		shutdownFn:     sFn,
		activeCmds:     make(map[*exec.Cmd]struct{}),
		fetchStats:     make(map[string]*fetchStat),
		maxFileSems:    defaultMaxFileSems,
		maxHTTP200Body: defaultMaxHTTP200Body,
	}
}

// RegisterFetch 记录一次 Range GET 的起始时间，供 status 监控。
func (s *Scheduler) RegisterFetch(requestID string, fsID, off, length int64) {
	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()
	if _, exists := s.fetchStats[requestID]; !exists {
		s.fetchStats[requestID] = &fetchStat{FsID: fsID, Off: off, Length: length, Started: time.Now()}
	}
}

// UnregisterFetch 清除一次 Range GET 的记录。
func (s *Scheduler) UnregisterFetch(requestID string) {
	s.fetchMu.Lock()
	delete(s.fetchStats, requestID)
	s.fetchMu.Unlock()
}

// StuckFetches 返回运行时间超过 threshold 的活跃 fetch（疑似卡死）。
func (s *Scheduler) StuckFetches(threshold time.Duration) []fetchStat {
	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()
	now := time.Now()
	var stuck []fetchStat
	for id, st := range s.fetchStats {
		if now.Sub(st.Started) > threshold {
			stuck = append(stuck, *st)
			_ = id // requestID 仅用于 map key，状态输出用路径/范围
		}
	}
	return stuck
}

// ActiveFetchCount 返回当前活跃的 Range GET 数量。
func (s *Scheduler) ActiveFetchCount() int {
	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()
	return len(s.fetchStats)
}

// Shutdown 取消所有进行中的 curl 下载（Ctrl+C / 卸载时调用）。
// 1) 取消 shutdownCtx（阻止新 curl 启动）
// 2) 强杀所有活跃 curl 进程（不等 ctx 传播）
func (s *Scheduler) Shutdown() {
	s.shutdownFn() // 取消 shutdownCtx
	s.activeMu.Lock()
	cmds := make([]*exec.Cmd, 0, len(s.activeCmds))
	for cmd := range s.activeCmds {
		cmds = append(cmds, cmd)
	}
	s.activeMu.Unlock()
	for _, cmd := range cmds {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
}

// IsShutdown 检查是否已关闭（FUSE Read 入口用，不依赖 ctx 传播）。
func (s *Scheduler) IsShutdown() bool {
	select {
	case <-s.shutdownCtx.Done():
		return true
	default:
		return false
	}
}

// SetExtraHeaders 设置每次请求附加的 header（如 Cookie）。
// Header 通过 curl --config - 从 stdin 传入，不会出现在 argv 中（B-03）。
func (s *Scheduler) SetExtraHeaders(headers map[string]string) {
	s.extraHeaders = headers
}

// getFileSem 返回 fsID 对应的 per-file 信号量并增加引用计数。
// 调用方（FetchRange）必须在结束使用后调用 releaseFileSem。
func (s *Scheduler) getFileSem(fsID int64) *semRef {
	// 检查容量，超限则清理。CleanupFileSems 会自行加 cleanupMu，不能在本函数持锁时调用。
	if s.semCount.Load() > int64(s.maxFileSems) {
		log.Printf("fileSems capacity exceeded (%d > %d), cleaning up", s.semCount.Load(), s.maxFileSems)
		s.CleanupFileSems()
	}
	cap := s.perFileCap
	if cap < 1 {
		cap = 1
	}

	// 与 CleanupFileSems 串行化：避免刚 LoadOrStore 但尚未 refs.Add 时被删除，
	// 导致同一 fsID 同时存在两个信号量。
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	if val, ok := s.fileSems.Load(fsID); ok {
		ref := val.(*semRef)
		ref.refs.Add(1)
		return ref
	}
	ref := &semRef{sem: make(chan struct{}, cap)}
	ref.refs.Add(1)
	s.fileSems.Store(fsID, ref)
	s.semCount.Add(1)
	return ref
}

// releaseFileSem 减少 per-file 信号量引用计数；实际删除由 CleanupFileSems 完成。
func (s *Scheduler) releaseFileSem(ref *semRef) {
	if ref == nil {
		return
	}
	ref.refs.Add(-1)
}

// SetPerFileCap 设置单文件最大并发 Range 数（默认 1=串行）。
// >1 时同文件的多个 Range GET 可在信号量内并行，但仍受 globalSem（全局 max-parallel）约束。
func (s *Scheduler) SetPerFileCap(n int) {
	if n >= 1 {
		s.perFileCap = n
	}
}

// SetMaxFileSems 设置 per-file 信号量上限。
func (s *Scheduler) SetMaxFileSems(max int) {
	if max > 0 {
		s.maxFileSems = max
	}
}

// SetMaxHTTP200Body 设置 200 fallback 允许接受的最大响应体（字节）。
func (s *Scheduler) SetMaxHTTP200Body(n int64) {
	if n > 0 {
		s.maxHTTP200Body = n
	}
}

// CleanupFileSems 清理无活跃使用者的 per-file 信号量，防止 sync.Map 无限增长。
// 只有 refs==0（没有 FetchRange 持有）且 channel 为空（没有正在执行/等待的 acquire）时才删除。
func (s *Scheduler) CleanupFileSems() {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	s.fileSems.Range(func(key, value interface{}) bool {
		ref := value.(*semRef)
		if ref.refs.Load() == 0 && len(ref.sem) == 0 {
			// CompareAndDelete 仅在我们真正删除成功时返回 true，并发清理不会重复对同一条目 -1。
			if s.fileSems.CompareAndDelete(key, value) {
				s.semCount.Add(-1)
			}
		}
		return true
	})
}

// FetchRange 执行单次 Range GET。fsID 用于 per-file 限流（D2）。
// 重试时携带相同 requestID，防止 CDN 缓存污染。
func (s *Scheduler) FetchRange(ctx context.Context, fsID int64, dlink string, off, length int64) ([]byte, error) {
	if length <= 0 {
		return []byte{}, nil
	}
	if err := validateHTTPURL(dlink); err != nil {
		return nil, err
	}
	fileRef := s.getFileSem(fsID)
	fileSem := fileRef.sem
	defer s.releaseFileSem(fileRef)

	// 仅作为监控/日志的本地唯一 ID；真正的幂等由 uploadid+partseq / Range 语义保证。
	requestID := fmt.Sprintf("fetch-%d", s.reqCounter.Add(1))
	s.RegisterFetch(requestID, fsID, off, length)
	defer s.UnregisterFetch(requestID) // 函数退出时清理（成功/失败/重试耗尽/ctx取消）

	var lastErr error
	for attempt := 0; attempt <= 3; attempt++ {
		// 调度器关闭后不再重试，返回明确错误（OCR-47）。
		if s.IsShutdown() {
			return nil, ErrShuttingDown
		}
		if attempt > 0 {
			backoff := time.Duration(300*attempt)*time.Millisecond +
				time.Duration(time.Now().UnixNano()%int64(150*time.Millisecond))
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-s.shutdownCtx.Done():
				return nil, ErrShuttingDown
			case <-time.After(backoff):
			}
		}

		// 获取信号量：先 per-file 后全局（B-13）。若先占全局，单文件内排队的请求会
		// 长期占用全局槽位，导致其他文件被队头阻塞。释放顺序与获取相反。
		var data []byte
		err := func() error {
			if err := s.acquireSem(ctx, fileSem); err != nil {
				return err
			}
			if err := s.acquireSem(ctx, s.globalSem); err != nil {
				<-fileSem
				return err
			}
			defer func() {
				<-s.globalSem
				<-fileSem
			}()
			var err error
			data, err = s.doFetch(ctx, dlink, off, length, requestID)
			return err
		}()

		if err != nil {
			lastErr = err
			// 403/416 不重试（由上层第一现场刷新 dlink）；协议/参数错误重试也不会成功。
			if errors.Is(err, ErrCDNForbidden) ||
				errors.Is(err, ErrRangeNotSatisfiable) ||
				errors.Is(err, ErrInvalidURL) ||
				errors.Is(err, ErrContentRangeMismatch) ||
				errors.Is(err, ErrResponseTooLarge) {
				return nil, err
			}
			if s.IsShutdown() {
				return nil, ErrShuttingDown
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		return data, nil
	}
	return nil, lastErr
}

// acquireSem 带 ctx/shutdown 取消获取信号量；失败时保证没有占用任何槽位。
func (s *Scheduler) acquireSem(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.shutdownCtx.Done():
		return ErrShuttingDown
	}
}

func (s *Scheduler) doFetch(ctx context.Context, dlink string, off, length int64, requestID string) ([]byte, error) {
	end := off + length - 1

	// 所有下载统一用 curl（CDN URL 是一次性的；Go HTTP client 的 TLS 指纹会被 CDN 拒绝）
	return s.doFetchCurl(ctx, dlink, off, end, length, requestID)
}

// doFetchCurl 用 curl 下载数据。
// 两步：1）获取 CDN URL（从 PCS redirect） 2）用 curl 从 CDN 下载（不带 PCS headers）。
// 使用 mergedCtx 确保 Shutdown() 或 FUSE 操作取消时 curl 立即被杀。
// 活跃 curl 进程注册到 activeCmds，Shutdown() 时强杀。
// requestID 用于重试时标识相同请求，防止 CDN 缓存污染。
func (s *Scheduler) doFetchCurl(ctx context.Context, dlink string, off, end, length int64, requestID string) ([]byte, error) {
	// 合并操作 ctx 和 shutdown ctx：任一取消则 curl 立即被杀
	mergedCtx, mergedCancel := context.WithCancel(ctx)
	defer mergedCancel() // 无论成功/失败都结束 watcher goroutine，避免每次 Range 泄漏
	go func() {
		select {
		case <-s.shutdownCtx.Done():
			mergedCancel()
		case <-mergedCtx.Done():
		}
	}()

	if os.Getenv("BDFS_DEBUG") != "" {
		log.Printf("doFetchCurl: requestID=%s range=%d-%d length=%d", requestID, off, end, length)
	}

	// 第一步：对 dlink 直接发 Range GET。
	// - Pan API 的 PCS dlink 会 302 到 CDN（Location）；
	// - Core PCS locatedownload 返回的是 CDN 直链，会直接 200/206 返回数据。
	// 两种都要支持：body 写临时文件（不回显二进制），响应头 + -w 元数据走 stdout。
	// Cookie 等敏感 header 通过 `--config -` 从 stdin 传入，避免出现在 ps 可见的 argv（B-03）。
	curlTimeoutSec := int(s.curlTimeout.Seconds())
	if curlTimeoutSec < 10 {
		curlTimeoutSec = 10
	}
	bodyFile, bodyErr := os.CreateTemp("", "bdfs-curl-body-*")
	if bodyErr != nil {
		return nil, fmt.Errorf("create curl body temp file: %w", bodyErr)
	}
	bodyPath := bodyFile.Name()
	_ = bodyFile.Close()
	defer os.Remove(bodyPath)

	rangeHeader := fmt.Sprintf("bytes=%d-%d", off, end)
	getArgs := []string{"-sS", "--max-time", fmt.Sprintf("%d", curlTimeoutSec),
		"--http1.1",
		"-H", "Connection: close",
		"-H", "User-Agent: pan.baidu.com",
		"-H", "Range: " + rangeHeader,
		"-o", bodyPath,
		"-D", "-",
		"-w", "\nHTTP_CODE %{http_code} %{size_download}"}
	headerConfig := curlHeaderConfig(s.extraHeaders)
	if headerConfig != "" {
		getArgs = append(getArgs, "--config", "-")
	}
	// `--` 终止选项解析，避免以 '-' 开头的 URL 被 curl 当成参数（B-26）。
	getArgs = append(getArgs, "--", dlink)

	cmd := exec.CommandContext(mergedCtx, "curl", getArgs...)
	if headerConfig != "" {
		cmd.Stdin = strings.NewReader(headerConfig)
	}
	s.trackCmd(cmd)
	out, err := cmd.Output()
	s.untrackCmd(cmd)
	if err != nil {
		return nil, fmt.Errorf("curl range request failed: %w", err)
	}

	// 解析响应头中的 Location（CDN redirect）与 HTTP 状态码（语义化错误映射）。
	// 状态码优先取 -w 标记，兜底取响应头首行 "HTTP/1.1 4xx"。
	cdnURL := ""
	statusCode := ""
	downloaded := ""
	for _, line := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "HTTP/") {
			fields := strings.Fields(trimmed)
			if len(fields) >= 2 {
				statusCode = fields[1]
			}
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "http_code ") {
			fields := strings.Fields(trimmed)
			if len(fields) >= 2 {
				statusCode = fields[1]
			}
			if len(fields) >= 3 {
				downloaded = fields[2]
			}
			continue
		}
		if cdnURL == "" && strings.HasPrefix(strings.ToLower(trimmed), "location:") {
			cdnURL = strings.TrimSpace(trimmed[len("location:"):])
		}
	}

	// PCS 返回的 CDN 级错误直接语义化，交由上层刷新 dlink（403/416 不重试）。
	switch statusCode {
	case "403":
		return nil, ErrCDNForbidden
	case "416":
		return nil, ErrRangeNotSatisfiable
	}

	if cdnURL == "" {
		// 没有 Location：Core locatedownload 等直链会直接返回 200/206 数据。
		// 只有 200/206 才接受；其它状态不能当文件内容返回。
		if statusCode != "200" && statusCode != "206" {
			return nil, fmt.Errorf("no Location header in PCS response (http %s)", statusCode)
		}
		data, rerr := os.ReadFile(bodyPath)
		if rerr != nil {
			return nil, fmt.Errorf("read direct body: %w", rerr)
		}
		if downloaded != "" && downloaded != fmt.Sprintf("%d", len(data)) {
			return nil, ErrShortRead
		}
		return s.validateRangeResponse(out, data, statusCode, off, end, length)
	}
	// CDN URL 来自远端响应头，必须限制协议并拒绝以 '-' 开头的值（B-26）。
	if err := validateHTTPURL(cdnURL); err != nil {
		return nil, err
	}

	// 第二步：从 CDN 下载数据（仅 PCS 302 场景）。CDN 防盗链要求 User-Agent=pan.baidu.com
	// 且必须 Connection: close（keep-alive 连接会被 CDN 拒绝），--http1.1 确保 HTTPS 生效。
	// 响应头写入 0600 临时文件（-D <file>），body 保持纯净，便于校验 206 的 Content-Range（B-27）。
	hdrFile, hdrErr := os.CreateTemp("", "bdfs-curl-hdr-*")
	if hdrErr != nil {
		return nil, fmt.Errorf("create curl header temp file: %w", hdrErr)
	}
	hdrPath := hdrFile.Name()
	_ = hdrFile.Close()
	defer os.Remove(hdrPath)

	cmd2 := exec.CommandContext(mergedCtx, "curl", "-sS", "-f", "--max-time", fmt.Sprintf("%d", curlTimeoutSec),
		"--http1.1",
		"-H", "Connection: close",
		"-H", "User-Agent: pan.baidu.com",
		"-H", "Range: "+rangeHeader,
		"-D", hdrPath,
		"-o", "-",
		"-w", "\nBDFS_META %{http_code} %{size_download}",
		"--",
		cdnURL,
	)
	s.trackCmd(cmd2)
	var stdout bytes.Buffer
	cmd2.Stdout = &stdout
	err = cmd2.Start()
	if err == nil {
		// 竞态等待 curl 退出：即使 curl --max-time 未生效（卡在网络层或进程无响应），
		// 也保证 Wait() 不永久阻塞。客户端死亡时 FUSE ctx 不取消，必须显式兜底。
		waitDone := make(chan error, 1)
		go func() { waitDone <- cmd2.Wait() }()

		waitTimeout := s.curlTimeout + 10*time.Second
		select {
		case err = <-waitDone:
			// curl 正常结束（含被 mergedCtx 取消）
		case <-time.After(waitTimeout):
			log.Printf("doFetchCurl: download timed out after %v, killing range (off=%d len=%d)", waitTimeout, off, length)
			mergedCancel()
			_ = cmd2.Process.Kill()
			err = <-waitDone // 等待进程真正退出，避免僵尸
		}
	}
	s.untrackCmd(cmd2)

	// 读取独立文件中的响应头（不影响 body）。
	headerBytes, _ := os.ReadFile(hdrPath)

	// curl -w 在 body 末尾追加一行元数据；先剥离再判断 HTTP 状态与长度。
	raw := stdout.Bytes()
	metaIdx := bytes.LastIndex(raw, []byte("\nBDFS_META "))
	var status string
	data := raw
	if metaIdx >= 0 {
		meta := strings.Fields(string(raw[metaIdx+1:]))
		if len(meta) >= 3 {
			status, downloaded = meta[1], meta[2]
		}
		data = raw[:metaIdx]
	}

	switch status {
	case "403":
		return nil, ErrCDNForbidden
	case "416":
		return nil, ErrRangeNotSatisfiable
	}
	if err != nil {
		return nil, fmt.Errorf("curl CDN download failed: %w", err)
	}
	if metaIdx < 0 {
		return nil, fmt.Errorf("curl CDN response missing status metadata")
	}
	if downloaded != "" && downloaded != fmt.Sprintf("%d", len(data)) {
		return nil, ErrShortRead
	}
	return s.validateRangeResponse(headerBytes, data, status, off, end, length)
}

// validateRangeResponse 统一校验 206/200 区间响应，避免 PCS 302 与直链两条路径语义漂移。
func (s *Scheduler) validateRangeResponse(headerBytes []byte, data []byte, status string, off, end, length int64) ([]byte, error) {
	switch status {
	case "206":
		// 正常区间响应：校验 Content-Range 起止，防止 CDN 误缓存导致读错区间（B-27）。
		if err := validateContentRange(headerBytes, off, end); err != nil {
			return nil, err
		}
	case "200":
		// 部分 CDN/测试服务器忽略 Range，返回整个对象；按请求区间精确 copy，
		// 避免返回的切片持有整个响应体 backing array（B-11）。
		// 非零 offset 时，body 长度必须覆盖 off+length；若只返回 length 字节，
		// 那是文件开头而非请求区间，绝不能当成功返回（会读错数据）。
		maxBody := s.maxHTTP200Body
		if maxBody <= 0 {
			maxBody = defaultMaxHTTP200Body
		}
		if int64(len(data)) > maxBody {
			return nil, fmt.Errorf("%w: %d bytes exceeds limit %d", ErrResponseTooLarge, len(data), maxBody)
		}
		if off > 0 {
			if int64(len(data)) < off+length {
				return nil, ErrShortRead
			}
			data = append([]byte(nil), data[off:off+length]...)
		} else {
			if int64(len(data)) < length {
				return nil, ErrShortRead
			}
			data = append([]byte(nil), data[:length]...)
		}
	default:
		return nil, fmt.Errorf("curl CDN unexpected HTTP status %q for range bytes=%d-%d", status, off, end)
	}
	if int64(len(data)) != length {
		return nil, ErrShortRead
	}
	return data, nil
}

// curlHeaderConfig 生成 curl --config 配置，用 header = "..." 的形式注入请求头。
// 配置通过 stdin 交给 curl，凭据不会出现在 argv/ps 中（B-03）。
func curlHeaderConfig(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		v := strings.ReplaceAll(headers[k], "\r", "")
		v = strings.ReplaceAll(v, "\n", "")
		b.WriteString("header = ")
		b.WriteString(curlQuote(k + ": " + v))
		b.WriteByte('\n')
	}
	return b.String()
}

// curlQuote 按 curl 配置文件的双引号转义规则引用字符串。
func curlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// validateHTTPURL 拒绝以 '-' 开头的 URL，仅允许 http/https 且必须有 host。
func validateHTTPURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("%w: empty URL", ErrInvalidURL)
	}
	if strings.HasPrefix(raw, "-") {
		return fmt.Errorf("%w: URL must not start with '-': %q", ErrInvalidURL, raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return fmt.Errorf("%w: scheme %q is not allowed (only http/https)", ErrInvalidURL, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("%w: missing host in %q", ErrInvalidURL, raw)
	}
	return nil
}

// contentRangeValue 从原始响应头中提取最后一个 Content-Range 值（兼容代理产生的多个 header block）。
func contentRangeValue(headers []byte) (string, bool) {
	var value string
	found := false
	for _, line := range strings.Split(string(headers), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		idx := strings.IndexByte(line, ':')
		if idx < 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(line[:idx]), "Content-Range") {
			value = strings.TrimSpace(line[idx+1:])
			found = true
		}
	}
	return value, found
}

// validateContentRange 校验 206 响应的 Content-Range 是否与请求区间一致。
func validateContentRange(headers []byte, off, end int64) error {
	value, ok := contentRangeValue(headers)
	if !ok {
		return fmt.Errorf("%w: missing Content-Range header for bytes=%d-%d", ErrContentRangeMismatch, off, end)
	}
	start, gotEnd, total, hasTotal, err := parseContentRange(value)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrContentRangeMismatch, err)
	}
	if start != off || gotEnd != end {
		return fmt.Errorf("%w: got bytes %d-%d, want bytes %d-%d", ErrContentRangeMismatch, start, gotEnd, off, end)
	}
	if hasTotal && total <= end {
		return fmt.Errorf("%w: total %d does not cover end %d", ErrContentRangeMismatch, total, end)
	}
	return nil
}

// parseContentRange 解析 "bytes start-end/total"（total 可为 "*"）。
func parseContentRange(v string) (start, end, total int64, hasTotal bool, err error) {
	v = strings.TrimSpace(v)
	const prefix = "bytes "
	if len(v) < len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		err = fmt.Errorf("malformed Content-Range %q", v)
		return
	}
	rest := strings.TrimSpace(v[len(prefix):])
	slash := strings.LastIndex(rest, "/")
	if slash < 0 {
		err = fmt.Errorf("malformed Content-Range %q", v)
		return
	}
	rangePart := strings.TrimSpace(rest[:slash])
	totalPart := strings.TrimSpace(rest[slash+1:])
	dash := strings.Index(rangePart, "-")
	if dash <= 0 || dash == len(rangePart)-1 {
		err = fmt.Errorf("malformed Content-Range %q", v)
		return
	}
	start, err = strconv.ParseInt(strings.TrimSpace(rangePart[:dash]), 10, 64)
	if err != nil {
		err = fmt.Errorf("malformed Content-Range %q: %v", v, err)
		return
	}
	end, err = strconv.ParseInt(strings.TrimSpace(rangePart[dash+1:]), 10, 64)
	if err != nil {
		err = fmt.Errorf("malformed Content-Range %q: %v", v, err)
		return
	}
	if end < start {
		err = fmt.Errorf("malformed Content-Range %q: end before start", v)
		return
	}
	if totalPart != "*" {
		total, err = strconv.ParseInt(totalPart, 10, 64)
		if err != nil {
			err = fmt.Errorf("malformed Content-Range %q: %v", v, err)
			return
		}
		hasTotal = true
	}
	return
}

// trackCmd 注册活跃 curl 进程（Shutdown 时可强杀）
func (s *Scheduler) trackCmd(cmd *exec.Cmd) {
	s.activeMu.Lock()
	s.activeCmds[cmd] = struct{}{}
	s.activeMu.Unlock()
}

// untrackCmd 注销已完成的 curl 进程
func (s *Scheduler) untrackCmd(cmd *exec.Cmd) {
	s.activeMu.Lock()
	delete(s.activeCmds, cmd)
	s.activeMu.Unlock()
}

// minInt 返回两个整数中较小的一个。
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
