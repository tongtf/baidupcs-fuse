package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"baidupcs-fuse/adapter"
	"baidupcs-fuse/download"
	"baidupcs-fuse/mount"
)

type fileEntry struct {
	path string
	size int64
}

func parseCreds(path string) (bduss, stoken string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var key, val string
		if i := strings.IndexByte(line, '='); i >= 0 {
			// 标准 env 文件格式：KEY=VALUE（也支持 export KEY=VALUE 的 VALUE 部分）。
			key = strings.TrimSpace(line[:i])
			key = strings.TrimPrefix(key, "export ")
			val = strings.TrimSpace(line[i+1:])
		} else {
			// 兼容旧的空白分隔格式：BDUSS xxx。
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			key, val = fields[0], fields[1]
		}
		val = strings.Trim(val, `"'`)
		switch strings.ToUpper(strings.TrimSpace(key)) {
		case "BDUSS":
			bduss = val
		case "STOKEN":
			stoken = val
		}
	}
	if bduss == "" {
		return "", "", fmt.Errorf("未从 %s 解析到 BDUSS", path)
	}
	return bduss, stoken, nil
}

func newClient(bduss, stoken string) adapter.PCSClient {
	return adapter.NewPanClient(bduss, stoken, 120*time.Second)
}

// ensureDir 递归创建目录（百度 API 要求父目录存在）。
func ensureDir(ctx context.Context, pc adapter.PCSClient, path string) error {
	if path == "" || path == "/" {
		return nil
	}
	trimmed := strings.TrimRight(path, "/")
	if trimmed == "" {
		return nil
	}
	parent := "/"
	// 没有 "/" 时（如 "a"）LastIndex 为 -1，不能直接切片。
	if i := strings.LastIndex(trimmed, "/"); i > 0 {
		parent = trimmed[:i]
	}
	if err := ensureDir(ctx, pc, parent); err != nil {
		return err
	}
	return pc.Mkdir(ctx, trimmed)
}

// uploadFile 先秒传，命中则直接落盘；否则退化为分片上传。
func uploadFile(ctx context.Context, pc adapter.PCSClient, localPath, remoteDir string) error {
	localPath = filepath.Clean(localPath)
	remotePath := strings.TrimRight(remoteDir, "/") + "/" + filepath.Base(localPath)

	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open local: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	size := fi.Size()
	sliceSize := int64(8 * 1024 * 1024)
	nSlices := (size + sliceSize - 1) / sliceSize
	if nSlices > 1024 {
		sliceSize = (size + 1023) / 1024
	}
	fmt.Printf("本地文件: %s  size=%d (%.2f GB)\n", localPath, size, float64(size)/(1024*1024*1024))

	blockListMD5 := make([]string, 0, nSlices)
	buf := make([]byte, sliceSize)
	contentHash := md5.New()

	// pass1: 整文件 content-md5 + 逐片 block-md5（秒传匹配键）
	for {
		n, rerr := readFull(f, buf)
		if rerr != nil {
			f.Close()
			return fmt.Errorf("read local: %w", rerr)
		}
		if n == 0 {
			break
		}
		contentHash.Write(buf[:n])
		sum := md5.Sum(buf[:n])
		blockListMD5 = append(blockListMD5, hex.EncodeToString(sum[:]))
	}
	f.Close()
	contentMD5 := hex.EncodeToString(contentHash.Sum(nil))

	if err := ensureDir(ctx, pc, filepath.Dir(remotePath)); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
	}

	// 秒传：content-md5 命中网盘已有文件则直接落盘（不产生实际流量）。
	fmt.Printf("尝试秒传 (content-md5=%s)...\n", contentMD5[:16])
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	rapidErr := pc.RapidUpload(rctx, remotePath, size, contentMD5, "", "", "", "", blockListMD5)
	cancel()
	if rapidErr == nil {
		fmt.Printf("秒传成功: %s\n", remotePath)
		return nil
	}
	if errors.Is(rapidErr, mount.ErrNeedUpload) || isRapidNotFound(rapidErr) {
		fmt.Printf("未命中秒传 (%v)，退化为分片上传\n", rapidErr)
	} else {
		fmt.Printf("秒传请求异常 (%v)，仍尝试分片上传\n", rapidErr)
	}

	return slowUpload(ctx, pc, localPath, remotePath, size, sliceSize, blockListMD5)
}

// slowUpload 分片上传：precreate → pass2 逐片传数据 → create 落盘。
func slowUpload(ctx context.Context, pc adapter.PCSClient, localPath, remotePath string, size, sliceSize int64, blockListMD5 []string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()

	nSlices := (size + sliceSize - 1) / sliceSize
	checksumMap := make(map[int]string, len(blockListMD5))
	for i, h := range blockListMD5 {
		checksumMap[i] = h
	}
	buf := make([]byte, sliceSize)

	uploadID, err := pc.PrecreateUpload(ctx, remotePath, size, blockListMD5)
	if err != nil {
		return fmt.Errorf("precreate: %w", err)
	}
	if uploadID == "" {
		// 空 uploadid 表示服务端认为文件已存在（秒传命中），不是错误。
		fmt.Printf("秒传/文件已存在: %s（无需分片上传）\n", remotePath)
		return nil
	}

	fmt.Printf("分片上传: %s (%.2f GB), %d 片\n", filepath.Base(remotePath), float64(size)/(1024*1024*1024), nSlices)
	t0 := time.Now()
	for seq := int64(0); seq < nSlices; seq++ {
		n, rerr := readFull(f, buf)
		if rerr != nil {
			return fmt.Errorf("read local slice %d: %w", seq, rerr)
		}
		if n == 0 {
			break
		}
		offset := seq * sliceSize
		if _, err := pc.UploadSlice(ctx, uploadID, remotePath, int(seq), offset, buf[:n]); err != nil {
			return fmt.Errorf("upload slice %d: %w", seq, err)
		}
		if (seq+1)%32 == 0 || seq+1 == nSlices {
			fmt.Printf("  已传 %d/%d 片 (%.0f%%), %.0fs\n",
				seq+1, nSlices, float64(seq+1)/float64(nSlices)*100, time.Since(t0).Seconds())
		}
	}
	if err := pc.CreateSuperFile(ctx, uploadID, remotePath, size, checksumMap); err != nil {
		return fmt.Errorf("create: %w", err)
	}
	fmt.Printf("分片上传完成: %s  耗时 %.0fs\n", remotePath, time.Since(t0).Seconds())
	return nil
}

// isRapidNotFound 将"网盘不存在该文件"类错误识别为秒传未命中（非致命）。
func isRapidNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, k := range []string{"needupload", "不存在", "not exist", "不存在于网盘"} {
		if strings.Contains(msg, k) {
			return true
		}
	}
	return false
}

// readFull 读满 buf 或遇到 EOF；返回实际字节数。
// 非 EOF 的读取错误必须向上返回，避免把磁盘/网络错误当作正常结尾而截断上传。
func readFull(f *os.File, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := f.Read(buf[total:])
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
	}
	return total, nil
}

// dlinkHost 安全提取 dlink 主机名用于日志；非法 URL 不 panic、不打印完整链接。
func dlinkHost(dlink string) string {
	u, err := url.Parse(dlink)
	if err != nil || u.Host == "" {
		return "(invalid dlink)"
	}
	return u.Host
}

// diag 用几十 KB 小请求试不同头组合，找出当前 CDN 节点接受哪套。
func diag(ctx context.Context, dlink string) error {
	fmt.Printf("诊断 dlink 节点头部策略: %s\n", dlinkHost(dlink))

	apply := func(h http.Header) {
		h.Set("User-Agent", "pan.baidu.com")
	}
	cases := []struct {
		name string
		fn   func(http.Header)
	}{
		{"UA-only (Connection:close)", apply},
		{"+Referer pan.baidu.com", func(h http.Header) {
			h.Set("User-Agent", "pan.baidu.com")
			h.Set("Referer", "https://pan.baidu.com/")
		}},
		{"+Referer+Accept+Lang", func(h http.Header) {
			h.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) pan.baidu.com")
			h.Set("Referer", "https://pan.baidu.com/")
			h.Set("Accept", "*/*")
			h.Set("Accept-Language", "zh-CN,zh;q=0.9")
		}},
		{"无Range (整头探测)", func(h http.Header) {
			h.Set("User-Agent", "pan.baidu.com")
			h.Set("Referer", "https://pan.baidu.com/")
		}},
	}
	for i, c := range cases {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlink, nil)
		if err != nil {
			fmt.Printf("[%2d] %-28s ERROR invalid dlink: %v\n", i, c.name, err)
			continue
		}
		c.fn(req.Header)
		req.Header.Set("Connection", "close")
		req.Header.Set("Range", "bytes=0-65535") // 只拉 64KB，便宜
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			fmt.Printf("[%2d] %-28s ERROR %v\n", i, c.name, err)
			continue
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		status := "ok"
		if resp.StatusCode >= 400 {
			status = fmt.Sprintf("HTTP%d", resp.StatusCode)
		}
		fmt.Printf("[%2d] %-28s -> %s (got=%d bytes)\n", i, c.name, status, n)
	}

	// 真·curl（复刻 scheduler step-1）：看 dlink 直打的 redirect/status/headers。
	// 仅下载前 64KB 到临时文件，避免诊断时把整个文件拉下来。
	fmt.Println("\n-- curl -v dlink（生产 step-1 同款）--")
	bodyFile, err := os.CreateTemp("", "bdfs-probe-body-*.bin")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	bodyPath := bodyFile.Name()
	bodyFile.Close()
	defer os.Remove(bodyPath)

	variants := []struct {
		name    string
		headers []string
	}{
		{"裸 (step-1 现状)", nil},
		{"+Browser UA/Referer", []string{
			"User-Agent: Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/120 Safari/537.36",
			"Referer: https://pan.baidu.com/",
		}},
	}
	for _, v := range variants {
		args := []string{
			"-sSv", "--max-time", "15",
			"--range", "0-65535", // 只取 64KB
			"--max-filesize", "1048576",
			"-o", bodyPath, "-D", "-",
			"-w", "\nHTTP_CODE %{http_code}\n",
		}
		for _, h := range v.headers {
			args = append(args, "-H", h)
		}
		// 防止 dlink 以 "-" 开头被当作 curl 选项
		args = append(args, "--", dlink)
		out, err := exec.Command("curl", args...).CombinedOutput()
		fmt.Printf("\n== %s ==\n", v.name)
		if err != nil {
			fmt.Printf("curl exit: %v\n", err)
		}
		for _, line := range strings.Split(string(out), "\n") {
			l := strings.ToLower(line)
			if strings.HasPrefix(l, "http/") || strings.Contains(l, "location:") ||
				strings.HasPrefix(l, "http_code ") || strings.Contains(l, "<") {
				fmt.Printf("  %s\n", strings.TrimSpace(line))
			}
		}
		if b, err := os.ReadFile(bodyPath); err == nil && len(b) > 0 {
			if len(b) > 512 {
				b = b[:512]
			}
			fmt.Printf("  [body %d bytes] %q\n", len(b), string(b))
		}
	}
	return nil
}

// probeOpenFunc 打开待测文件；返回 reader 与清理函数（停止 scheduler）。
type probeOpenFunc func(ctx context.Context, pc adapter.PCSClient, remotePath, bduss string) (mount.RemoteReader, func(), error)

// runProbe 使用生产同款 download scheduler 打开文件并做单连接/并发对比。
func runProbe(ctx context.Context, pc adapter.PCSClient, remotePath string, nConc int, bduss string) error {
	return runProbeWith(ctx, pc, remotePath, nConc, bduss, func(ctx context.Context, pc adapter.PCSClient, remotePath, bduss string) (mount.RemoteReader, func(), error) {
		sched := download.NewScheduler(nConc+16, 2*time.Minute, 5*time.Minute)
		// 文件实际切分段数 <= nConc；提前放开 per-file cap，等价于按实际段数放开。
		sched.SetPerFileCap(nConc)
		if bduss != "" {
			sched.SetExtraHeaders(map[string]string{"Cookie": "BDUSS=" + bduss})
		}
		bfs := adapter.NewBaiduCloudFS(pc, adapter.NewDlinkCache(30*time.Minute), "")
		bfs.SetFetcher(sched.FetchRange)
		reader, err := bfs.OpenRead(ctx, remotePath)
		if err != nil {
			sched.Shutdown()
			return nil, nil, fmt.Errorf("OpenRead 失败(method=download/locatedownload 均不可用): %w", err)
		}
		return reader, sched.Shutdown, nil
	})
}

func runProbeWith(ctx context.Context, pc adapter.PCSClient, remotePath string, nConc int, bduss string, open probeOpenFunc) error {
	fmt.Printf("\n待测文件: %s\n", remotePath)

	// 取 size + fsID（Stat 走接口，无需 LocateDownload）。
	entry, err := pc.Stat(ctx, remotePath)
	if err != nil {
		return fmt.Errorf("Stat 失败: %w", err)
	}
	fsID, size := entry.FSID, entry.Size

	reader, stop, err := open(ctx, pc, remotePath, bduss)
	if err != nil {
		return err
	}
	if stop != nil {
		defer stop()
	}
	defer reader.Close()
	fmt.Printf("fsID=%d size=%d\n", fsID, size)

	chunks := make([][2]int64, 0, nConc)
	step := (size + int64(nConc) - 1) / int64(nConc)
	for i := 0; i < nConc; i++ {
		off := int64(i) * step
		if off >= size {
			break
		}
		length := size - off
		if length > step {
			length = step
		}
		chunks = append(chunks, [2]int64{off, length})
	}

	// 单连接基线：一次 Range GET 拉完整文件（一个 Range 请求即一条连接）。
	start := time.Now()
	baseData, baseErr := reader.ReadAt(ctx, 0, int(size))
	baseElapsed := time.Since(start)
	var n int64 = int64(len(baseData))
	baseMBPS := float64(n) / baseElapsed.Seconds() / (1024 * 1024)
	fmt.Printf("\n[单连接] %.1f MB in %.2fs -> %.1f MB/s (got=%d want=%d err=%v)\n",
		float64(n)/(1024*1024), baseElapsed.Seconds(), baseMBPS, n, size, baseErr)

	// 并发：单文件多段并行，需显式放开 per-file cap（默认=1 串行）。
	fmt.Printf("\n[并发 %d] 文件切成 %d 段同时拉取...\n", len(chunks), len(chunks))
	type res struct {
		idx int
		got int64
		err error
	}
	results := make([]res, len(chunks))
	start = time.Now()
	var wg sync.WaitGroup
	for i, c := range chunks {
		wg.Add(1)
		go func(idx int, cc [2]int64) {
			defer wg.Done()
			data, err := reader.ReadAt(ctx, cc[0], int(cc[1]))
			results[idx] = res{idx: idx, got: int64(len(data)), err: err}
		}(i, c)
	}
	wg.Wait()
	total := int64(0)
	for _, r := range results {
		total += r.got
		fmt.Printf("  chunk[%d] off=%d got=%d want=%d err=%v\n",
			r.idx, chunks[r.idx][0], r.got, chunks[r.idx][1], r.err)
	}
	pElapsed := time.Since(start)
	parMBPS := float64(total) / pElapsed.Seconds() / (1024 * 1024)
	fmt.Printf("\n[并发 %d] %.1f MB in %.2fs -> %.1f MB/s\n", len(chunks), float64(total)/(1024*1024), pElapsed.Seconds(), parMBPS)

	singleOK := baseErr == nil && n == size
	allChunkOK := total == size
	for _, r := range results {
		if r.err != nil {
			allChunkOK = false
		}
	}
	fmt.Printf("\n=== 结论 ===\n")
	fmt.Printf("单连接完整性: %v (got=%d/%d)\n", singleOK, n, size)
	fmt.Printf("并发完整性:   %v (总字节=%d/%d)\n", allChunkOK, total, size)
	if baseMBPS > 0 {
		ratio := parMBPS / baseMBPS
		fmt.Printf("加速比(并发/单连接): %.2fx\n", ratio)
		switch {
		case ratio >= float64(len(chunks))*0.75 && allChunkOK:
			fmt.Println("=> 服务端支持单文件并行：聚合吞吐随并发上升。")
		case ratio < 1.3:
			fmt.Println("=> 服务端限制单文件并行：并发未带来增益（按连接/账号限速）。")
		default:
			fmt.Println("=> 部分并行收益：有提升但未达线性，存在一定限流。")
		}
	}
	return nil
}

type probeDeps struct {
	getenv    func(string) string
	newClient func(bduss, stoken string) adapter.PCSClient
	upload    func(ctx context.Context, pc adapter.PCSClient, localPath, remoteDir string) error
	diag      func(ctx context.Context, pc adapter.PCSClient, remotePath string) error
	probe     func(ctx context.Context, pc adapter.PCSClient, remotePath string, nConc int, bduss string) error
}

func defaultProbeDeps() probeDeps {
	return probeDeps{
		getenv:    os.Getenv,
		newClient: newClient,
		upload:    uploadFile,
		diag:      runDiag,
		probe:     runProbe,
	}
}

// run 解析凭据/参数并分发子命令；返回错误而不是直接退出，便于验证参数优先级与
// 每个失败路径的错误上下文。
func run(args []string, deps probeDeps) error {
	credsPath := deps.getenv("BDFS_ENV")
	if credsPath == "" {
		if home, err := os.UserHomeDir(); err == nil {
			credsPath = filepath.Join(home, ".bdfs.env")
		}
	}

	// 先识别子命令/凭据路径覆盖并校验参数个数，避免 args[3] 越界 panic。
	cmd := ""
	if len(args) > 1 {
		switch args[1] {
		case "upload", "probe", "diag":
			cmd = args[1]
		default:
			// 兼容旧用法: parallelprobe <凭据文件> <子命令> ...
			credsPath = args[1]
			args = args[1:]
			if len(args) > 1 {
				switch args[1] {
				case "upload", "probe", "diag":
					cmd = args[1]
				}
			}
		}
	}
	switch cmd {
	case "upload":
		if len(args) < 4 {
			return fmt.Errorf("用法: parallelprobe [凭据文件] upload <本地文件> <远端目录>")
		}
	case "diag":
		if len(args) < 3 {
			return fmt.Errorf("用法: parallelprobe [凭据文件] diag <远端路径>")
		}
	}

	nConc := 4
	if v := deps.getenv("PARALLEL_N"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			nConc = n
		}
	}

	bduss, stoken, err := parseCreds(credsPath)
	if err != nil {
		return fmt.Errorf("解析凭据失败: %w", err)
	}
	// 不打印 BDUSS/STOKEN 的前缀、长度或任何片段。
	log.Printf("已加载凭据")

	ctx := context.Background()
	pc := deps.newClient(bduss, stoken)

	switch cmd {
	case "upload":
		if err := deps.upload(ctx, pc, args[2], args[3]); err != nil {
			return fmt.Errorf("上传失败: %w", err)
		}
		return nil
	case "diag":
		if err := deps.diag(ctx, pc, args[2]); err != nil {
			return err
		}
		return nil
	}

	remotePath := "/bdfuse-test/clip_vision_h.safetensors"
	if cmd == "probe" {
		remotePath = args[2]
	}
	if err := deps.probe(ctx, pc, remotePath, nConc, bduss); err != nil {
		return fmt.Errorf("探测失败: %w", err)
	}
	return nil
}

func main() {
	if err := run(os.Args, defaultProbeDeps()); err != nil {
		log.Fatal(err)
	}
}

// runDiag 先解析 dlink，再执行节点头部策略诊断。
func runDiag(ctx context.Context, pc adapter.PCSClient, remotePath string) error {
	dlink, _, _, _, err := pc.LocateDownload(ctx, remotePath)
	if err != nil {
		return fmt.Errorf("LocateDownload 失败: %w", err)
	}
	if err := diag(ctx, dlink); err != nil {
		return fmt.Errorf("诊断失败: %w", err)
	}
	return nil
}
