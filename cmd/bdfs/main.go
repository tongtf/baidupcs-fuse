package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"baidupcs-fuse/adapter"
	"baidupcs-fuse/config"
	"baidupcs-fuse/fuse"
)

const appID = 266719 // BaiduPCS-Go 应用 ID（Core PCS API 鉴权默认值；pan-api 不使用此值）

// refreshRequest/Response 与 fuse 包中的定义一致（用于 Unix socket 通信）。
type refreshRequest struct {
	Type string `json:"type"` // "refresh"（默认）或 "health"
	Path string `json:"path"`
}

type refreshResponse struct {
	OK            bool     `json:"ok"`
	Message       string   `json:"message"`
	Refreshed     int      `json:"refreshed"`
	ActiveFetches int      `json:"active_fetches"`
	StuckCount    int      `json:"stuck_count"`
	StuckDetail   []string `json:"stuck_detail"`
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "mount":
		cmdMount(os.Args[2:])
	case "status":
		cmdStatus(os.Args[2:])
	case "recover":
		cmdRecover(os.Args[2:])
	case "refresh":
		cmdRefresh(os.Args[2:])
	case "help", "-h", "--help":
		printUsage()
	default:
		// 兼容旧用法：直接当 mount 处理
		cmdMount(os.Args[1:])
	}
}

// updateEnvFile 更新 env 文件中的 STOKEN（原子写入：先写临时文件再 rename）。
// 保留注释与其他变量，避免刷新 STOKEN 时破坏用户配置。
func updateEnvFile(path, bduss, stoken string) error {
	var lines []string
	if data, err := os.ReadFile(path); err == nil {
		lines = strings.Split(string(data), "\n")
	} else if !os.IsNotExist(err) {
		return err
	}
	seenB, seenS := false, false
	out := make([]string, 0, len(lines)+2)
	for _, line := range lines {
		kv := strings.SplitN(strings.TrimSpace(line), "=", 2)
		if len(kv) == 2 {
			switch strings.ToUpper(strings.TrimSpace(kv[0])) {
			case "BDUSS":
				out = append(out, "BDUSS="+bduss)
				seenB = true
				continue
			case "STOKEN":
				out = append(out, "STOKEN="+stoken)
				seenS = true
				continue
			}
		}
		out = append(out, line)
	}
	if !seenB {
		out = append(out, "BDUSS="+bduss)
	}
	if !seenS {
		out = append(out, "STOKEN="+stoken)
	}
	content := strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n"

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".bdfs-env-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// loadCreds 从 KEY=VALUE 格式文件读取 BDUSS/STOKEN（与 updateEnvFile 写入格式一致）。
func loadCreds(path string) (bduss, stoken string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	for _, line := range splitLines(string(data)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		kv := strings.SplitN(line, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(kv[0])) {
		case "BDUSS":
			bduss = strings.TrimSpace(kv[1])
		case "STOKEN":
			stoken = strings.TrimSpace(kv[1])
		}
	}
	return bduss, stoken, nil
}

// loadCredsFromFile 读取 -env-file 指定的凭据文件；失败仅记录日志，不中断启动。
func loadCredsFromFile(envFile *string) (bduss, stoken string) {
	if envFile == nil || *envFile == "" {
		return "", ""
	}
	b, s, err := loadCreds(*envFile)
	if err != nil {
		log.Printf("读取凭据文件 %s 失败: %v", *envFile, err)
	}
	return b, s
}

func printUsage() {
	fmt.Fprintln(os.Stderr, "用法: bdfs <命令> [选项]")
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "命令:")
	fmt.Fprintln(os.Stderr, "  mount     挂载网盘到本地目录")
	fmt.Fprintln(os.Stderr, "  status    查看挂载状态和上传进度")
	fmt.Fprintln(os.Stderr, "  recover   恢复失败的上传")
	fmt.Fprintln(os.Stderr, "  refresh   刷新本地缓存")
	fmt.Fprintln(os.Stderr, "  help      显示帮助")
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "示例:")
	fmt.Fprintln(os.Stderr, "  bdfs mount -mount /mnt/pan -bduss 'xxx'")
	fmt.Fprintln(os.Stderr, "  bdfs mount -mount /mnt/pan -env-file ~/.bdfs.env   # 从文件读 BDUSS/STOKEN（推荐自启，不暴露命令行）")
	fmt.Fprintln(os.Stderr, "  BDFS_BDUSS=xxx bdfs mount -mount /mnt/pan            # 或走环境变量 $BDFS_BDUSS/$BDFS_STOKEN")
	fmt.Fprintln(os.Stderr, "  bdfs status")
	fmt.Fprintln(os.Stderr, "  bdfs recover -cache-dir ~/.cache/baidupcs-fuse")
	fmt.Fprintln(os.Stderr, "  bdfs refresh -path /docs      刷新指定目录缓存")
	fmt.Fprintln(os.Stderr, "  bdfs refresh                   刷新全部缓存目录")
}

// deriveAccountKey 由 BDUSS 派生稳定账户标识（不把原始凭据写进路径/日志）。
func deriveAccountKey(bduss string) string {
	if bduss == "" {
		return "default"
	}
	h := sha256.Sum256([]byte(bduss))
	return hex.EncodeToString(h[:6])
}

// resolveAccountDir 解析账户缓存目录：
// 显式 -account-key > BDUSS 派生 > root/current（上次 mount 写入）> default。
func resolveAccountDir(root, explicitKey, bduss string) (key, dir string) {
	key = explicitKey
	if key == "" && bduss != "" {
		key = deriveAccountKey(bduss)
	}
	if key == "" {
		if data, err := os.ReadFile(filepath.Join(root, "current")); err == nil {
			key = strings.TrimSpace(string(data))
		}
	}
	if key == "" {
		key = "default"
	}
	// account-key 会拼进缓存路径，禁止 ../、绝对路径等穿越形式。
	if key == "." || key == ".." || strings.ContainsAny(key, `/\\`) {
		key = deriveAccountKey(key)
	}
	return key, filepath.Join(root, key)
}

// writeCurrentAccount 记录当前账户，供 bdfs status（无 BDUSS）定位缓存目录。
func writeCurrentAccount(root, key string) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return
	}
	// 唯一临时文件：不同账户的 mount 可并发启动，不能共用 .current.tmp。
	f, err := os.CreateTemp(root, ".current-*")
	if err != nil {
		return
	}
	tmp := f.Name()
	defer os.Remove(tmp) // rename 成功后为 no-op
	_, werr := f.WriteString(key + "\n")
	cerr := f.Close()
	if werr != nil || cerr != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(root, "current"))
}

// ============================================================
// bdfs mount
// ============================================================

type mountSetup struct {
	opts    config.MountOptions
	cloudFS *adapter.BaiduCloudFS
	stop    func()
}

// prepareMount 解析参数、准备凭据/缓存目录/客户端/写支持，但不执行真正的 FUSE 挂载。
// 拆分后可在不挂载、不访问网络的前提下验证参数优先级、账户隔离与错误处理。
func prepareMount(args []string, getenv func(string) string) (*mountSetup, error) {
	def := config.DefaultOptions()
	fs := flag.NewFlagSet("mount", flag.ExitOnError)
	mountPoint := fs.String("mount", "", "本地挂载点路径（必填）")
	remotePath := fs.String("remote", def.RemotePath, "网盘远程路径")
	enableWrite := fs.Bool("enable-write", def.EnableWrite, "启用写支持（Phase 5）")
	allowOther := fs.Bool("allow-other", def.AllowOther, "允许其他用户访问")
	cacheDir := fs.String("cache-dir", def.CacheDir, "缓存目录（默认 ~/.cache/baidupcs-fuse）")
	readBlockSize := fs.Int64("read-block-size", def.ReadBlockSize, "读缓存块大小（字节，默认 32MB）")
	uploadSlice := fs.Int64("upload-slice-size", def.UploadSliceSize, "上传分片大小（字节，默认 8MB）")
	metadataTTL := fs.Duration("metadata-ttl", def.MetadataTTL, "文件 stat 缓存 TTL")
	dirTTL := fs.Duration("dir-ttl", def.DirTTL, "目录列表缓存 TTL（默认 5min）")
	dlinkTTL := fs.Duration("dlink-ttl", def.DlinkTTL, "dlink 缓存 TTL")
	maxParallel := fs.Int("max-parallel", def.MaxParallel, "全局最大并发下载数（默认 10）")
	maxUploadParallel := fs.Int("max-upload-parallel", def.MaxUploadParallel, "单文件上传分片并发数（默认 2，与下载限流解耦）")
	perFileSem := fs.Int("per-file-sem", def.PerFileSem, "单文件最大并发下载块数（默认1=串行；>1=启用单文件并行，需配合全局 max-parallel）")
	blockCacheSize := fs.Int64("block-cache-size", def.BlockCacheSize, "读缓存总容量（字节，默认 512MB）")
	curlTimeout := fs.Duration("curl-timeout", def.CurlTimeout, "curl 单次下载超时（默认 60s）")
	httpTimeout := fs.Duration("http-timeout", def.HttpTimeout, "HTTP 客户端超时（默认 120s）")
	commitTimeout := fs.Duration("commit-timeout", def.CommitTimeout, "关闭/fsync 时同步上传的最长等待（默认 30min，0=不限）")
	asyncClose := fs.Bool("async-close", def.AsyncClose, "Release 异步提交（默认 false：close 等待上传完成，失败返回 EIO）")
	bduss := fs.String("bduss", "", "BDUSS cookie（必填，从百度网盘登录获取）")
	stoken := fs.String("stoken", "", "STOKEN（可选，启用 PCS API 兼容模式）")
	useCorePcs := fs.Bool("use-core-pcs", false, "使用 Core PCS API（需 -bduss + -stoken；默认走 pan-api）")
	stokenRefresh := fs.Duration("stoken-refresh", 60*time.Minute, "STOKEN 自动刷新间隔（0=禁用）")
	accountKey := fs.String("account-key", "", "账户标识（默认由 BDUSS 派生；用于隔离缓存）")
	envFile := fs.String("env-file", "", "环境变量文件路径（刷新 STOKEN 时自动回写）")
	bdussFile := fs.String("bduss-file", "", "从文件读取 BDUSS（单行，避免命令行泄露）")
	dirRefreshInterval := fs.Duration("dir-refresh-interval", def.DirRefreshInterval, "后台目录刷新间隔（0=禁用）")
	diskCacheSize := fs.Int64("disk-cache-size", def.DiskCacheSize, "磁盘缓存容量（字节，默认 10GB，0=不限）")
	fs.Parse(args)
	// 必须在 Parse 之后检查：-cache-dir "" 会把空值写进指针。
	if *cacheDir == "" {
		*cacheDir = defaultCacheDir()
	}

	// 解析凭据：命令行 -bduss/-stoken > -env-file 文件 > 环境变量 $BDFS_BDUSS/$BDFS_STOKEN
	if *bduss == "" || *stoken == "" {
		b, s := loadCredsFromFile(envFile)
		if *bduss == "" && b != "" {
			*bduss = b
		}
		if *stoken == "" && s != "" {
			*stoken = s
		}
	}
	if *bduss == "" && *bdussFile != "" {
		if data, err := os.ReadFile(*bdussFile); err == nil {
			*bduss = strings.TrimSpace(string(data))
		} else {
			log.Printf("读取 -bduss-file %s 失败: %v", *bdussFile, err)
		}
	}
	if *bduss == "" {
		*bduss = getenv("BDFS_BDUSS")
	}
	if *stoken == "" {
		*stoken = getenv("BDFS_STOKEN")
	}

	if *mountPoint == "" {
		return nil, fmt.Errorf("错误: 必须提供 -mount 参数\n\n示例:\n  bdfs mount -mount /mnt/pan -bduss 'xxx'\n  bdfs mount -mount /mnt/pan -remote /我的音乐 -bduss 'xxx'")
	}
	if *bduss == "" {
		return nil, fmt.Errorf("错误: 必须提供 -bduss 参数\n获取方法: 浏览器登录 pan.baidu.com → F12 → Application → Cookies → BDUSS")
	}
	// Core PCS 写路径尚未通过真实账号验证（FIX-03）。默认拒绝，避免“假成功”丢写；
	// 仅在显式设置 BDFS_ALLOW_CORE_WRITE=1 时允许实验性使用。
	if *useCorePcs && *enableWrite && os.Getenv("BDFS_ALLOW_CORE_WRITE") != "1" {
		return nil, fmt.Errorf("错误: -use-core-pcs 的写路径尚未通过真机验证；请暂时使用默认 pan-api，或设置 BDFS_ALLOW_CORE_WRITE=1 进行实验")
	}

	accountKeyResolved, accountCacheDir := resolveAccountDir(*cacheDir, *accountKey, *bduss)
	*accountKey = accountKeyResolved
	if err := os.MkdirAll(accountCacheDir, 0700); err != nil {
		return nil, fmt.Errorf("创建缓存目录 %s 失败: %w", accountCacheDir, err)
	}
	writeCurrentAccount(*cacheDir, accountKeyResolved)

	opts := config.MountOptions{
		MountPoint:         *mountPoint,
		RemotePath:         *remotePath,
		EnableWrite:        *enableWrite,
		AllowOther:         *allowOther,
		CacheDir:           accountCacheDir,
		ReadBlockSize:      *readBlockSize,
		UploadSliceSize:    *uploadSlice,
		MetadataTTL:        *metadataTTL,
		DirTTL:             *dirTTL,
		DlinkTTL:           *dlinkTTL,
		MaxParallel:        *maxParallel,
		MaxUploadParallel:  *maxUploadParallel,
		CommitTimeout:      *commitTimeout,
		AsyncClose:         *asyncClose,
		PerFileSem:         *perFileSem,
		BlockCacheSize:     *blockCacheSize,
		CurlTimeout:        *curlTimeout,
		HttpTimeout:        *httpTimeout,
		AccountKey:         *accountKey,
		BDUSS:              *bduss,
		DirRefreshInterval: *dirRefreshInterval,
		DiskCacheSize:      *diskCacheSize,
	}

	stats := adapter.NewTransferStats()
	var pcsClient adapter.PCSClient
	if *useCorePcs {
		pcsClient = adapter.NewPCSClient(appID, *bduss, *stoken, opts.HttpTimeout)
	} else {
		pcsClient = adapter.NewPanClient(*bduss, *stoken, opts.HttpTimeout)
	}
	dlinkCache := adapter.NewDlinkCache(opts.DlinkTTL)
	cloudFS := adapter.NewBaiduCloudFS(pcsClient, dlinkCache, opts.AccountKey)
	cloudFS.SetTransferStats(stats)

	var stops []func()
	if *stokenRefresh > 0 && *stoken != "" {
		refresher := adapter.NewStokenRefresher(*bduss, *stoken, *stokenRefresh)
		refresher.OnRefresh = func(newToken string) {
			pcsClient.UpdateStoken(newToken)
			if *envFile != "" {
				if err := updateEnvFile(*envFile, *bduss, newToken); err != nil {
					log.Printf("STOKEN 回写 %s 失败: %v", *envFile, err)
				} else {
					log.Printf("STOKEN 已回写 %s", *envFile)
				}
			}
		}
		refresher.Start()
		stops = append(stops, refresher.Stop)
	}

	progressLog := adapter.NewProgressLogger(stats, 3*time.Second)
	progressLog.Start()
	stops = append(stops, progressLog.Stop)

	if opts.EnableWrite {
		cacheDirPath := opts.CacheDir
		if cacheDirPath == "" {
			home, _ := os.UserHomeDir()
			cacheDirPath = home + "/.cache/baidupcs-fuse"
		}
		stagingMgr := adapter.NewStagingManager(cacheDirPath, true)
		uploadSess := adapter.NewUploadSession(pcsClient, stagingMgr)
		uploadSess.SetSliceSize(opts.UploadSliceSize)
		uploadSess.SetMaxParallel(opts.MaxUploadParallel)
		uploadSess.SetTransferStats(stats)
		cloudFS.SetWriteSupport(stagingMgr, uploadSess)
		log.Println("写支持已启用（--enable-write）")
	}

	stop := func() {
		for i := len(stops) - 1; i >= 0; i-- {
			stops[i]()
		}
	}
	return &mountSetup{opts: opts, cloudFS: cloudFS, stop: stop}, nil
}

func cmdMount(args []string) {
	setup, err := prepareMount(args, os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer setup.stop()

	server, shutdownFn, err := fuse.Mount(setup.opts, setup.cloudFS)
	if err != nil {
		log.Fatalf("挂载失败: %v", err)
	}
	log.Printf("已挂载 %s → %s (PID %d)", setup.opts.MountPoint, setup.opts.RemotePath, os.Getpid())

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		s := <-sig
		log.Printf("收到 %v，正在退出（再按一次 Ctrl+C 强制退出）...", s)
		go func() {
			<-sig
			log.Printf("收到第二次中断，强制退出（未完成的上传保留在 failed-uploads 清单）")
			os.Exit(1)
		}()
		// 1. 取消所有进行中的 curl 下载（立即杀 curl 子进程）
		shutdownFn()
		// 2. 限时卸载：server.Unmount 可能等待内核 drain，不能无限阻塞。
		unmountBestEffort(server, setup.opts.MountPoint)
		// 3. 直接退出：内核自动 abort 所有 pending FUSE 操作
		os.Exit(0)
	}()

	server.Wait()
	// 干净卸载（fusermount -u / 内核卸载）后触发 shutdown：取消后台上传 + 刷盘收尾
	shutdownFn()
	log.Println("已退出")
}

// unmountBestEffort 限时尝试正常卸载；超时后用系统命令懒卸载/强制卸载。
// 目的：SIGTERM 后不留下 “Transport endpoint is not connected” 的挂载点。
func unmountBestEffort(server interface{ Unmount() error }, mountPoint string) {
	done := make(chan struct{})
	go func() {
		_ = server.Unmount()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(5 * time.Second):
		log.Printf("正常卸载超时，尝试系统卸载 %s", mountPoint)
	}
	for _, args := range [][]string{
		{"-l", mountPoint},
		{"-f", mountPoint},
	} {
		if err := exec.Command("umount", args...).Run(); err == nil {
			return
		}
	}
	log.Printf("警告: 自动卸载失败，请手动执行 umount %s", mountPoint)
}

// ============================================================
// bdfs status
// ============================================================

func cmdStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	cacheDir := fs.String("cache-dir", defaultCacheDir(), "缓存根目录")
	accountKey := fs.String("account-key", "", "账户标识（默认读取 current）")
	fs.Parse(args)
	if *cacheDir == "" {
		*cacheDir = defaultCacheDir()
	}
	runStatus(*cacheDir, *accountKey, os.Stdout)
}

// runStatus 打印上传进度、卡死提示、失败清单，并通过 socket 查询下载健康状态。
func runStatus(cacheDir, accountKey string, w io.Writer) {
	_, cacheDirResolved := resolveAccountDir(cacheDir, accountKey, "")

	fmt.Fprintln(w, "=== baidupcs-fuse 状态 ===")
	fmt.Fprintln(w)

	progressList, err := adapter.ListProgress(cacheDirResolved)
	if err != nil {
		fmt.Fprintf(w, "读取进度失败: %v\n", err)
	} else if len(progressList) == 0 {
		fmt.Fprintln(w, "活跃上传: 无")
	} else {
		fmt.Fprintf(w, "活跃上传: %d 个\n", len(progressList))
		for _, p := range progressList {
			pct := 0.0
			if p.TotalSlices > 0 {
				pct = float64(p.UploadedSlices) / float64(p.TotalSlices) * 100
			}
			barWidth := 30
			filled := int(pct / 100 * float64(barWidth))
			bar := ""
			for i := 0; i < barWidth; i++ {
				if i < filled {
					bar += "█"
				} else {
					bar += "░"
				}
			}
			fmt.Fprintf(w, "  %s\n", p.Path)
			fmt.Fprintf(w, "    [%s] %.1f%% (%d/%d 片)\n", bar, pct, p.UploadedSlices, p.TotalSlices)
			fmt.Fprintf(w, "    大小: %s / %s", formatSize(p.UploadedBytes), formatSize(p.TotalSize))
			if p.SpeedBps > 0 {
				fmt.Fprintf(w, " | 速度: %s", formatSpeed(p.SpeedBps))
			}
			fmt.Fprintf(w, " | 分片: %s\n", formatSize(p.SliceSize))
		}
		stuckUploads, _ := adapter.ListStuckUploads(cacheDirResolved)
		if len(stuckUploads) > 0 {
			fmt.Fprintf(w, "    [疑似卡死] %d 个（静默超2分钟，建议 mount recover）\n", len(stuckUploads))
		}
	}

	fmt.Fprintln(w)

	failedEntries, ferr := adapter.LoadFailedUploads(cacheDirResolved)
	if ferr != nil {
		fmt.Fprintf(w, "读取失败上传清单失败: %v\n", ferr)
	} else if len(failedEntries) == 0 {
		fmt.Fprintln(w, "失败上传: 无")
	} else {
		fmt.Fprintln(w, "失败上传:")
		for _, e := range failedEntries {
			fmt.Fprintf(w, "  %s → %s", e.LocalPath, e.RemotePath)
			if e.Size > 0 {
				fmt.Fprintf(w, " (%s)", formatSize(e.Size))
			}
			if e.Error != "" {
				fmt.Fprintf(w, " [%s]", e.Error)
			}
			fmt.Fprintln(w)
		}
	}

	queryHealth(cacheDirResolved, w)
}

// queryHealth 通过 Unix socket 向 running mount 请求健康状态并打印。
func queryHealth(cacheDir string, w io.Writer) {
	sockPath := filepath.Join(cacheDir, "refresh.sock")
	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "下载监控: 无法连接挂载进程（可能未运行或 socket 不可用）")
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	req := refreshRequest{Type: "health"}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return
	}
	var resp refreshResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return
	}

	fmt.Fprintln(w)
	fmt.Fprintf(w, "下载监控: %d 个活跃 Range GET", resp.ActiveFetches)
	if resp.StuckCount > 0 {
		fmt.Fprintf(w, "，⚠️ %d 疑似卡死（>30s）", resp.StuckCount)
	}
	fmt.Fprintln(w)
	for _, d := range resp.StuckDetail {
		fmt.Fprintf(w, "    ⏳ %s\n", d)
	}
}

// ============================================================
// bdfs recover
// ============================================================

type recoverOptions struct {
	cacheDir   string
	bduss      string
	stoken     string
	useCorePCS bool
}

// parseRecoverOptions 解析 recover 的参数与凭据优先级，不执行锁/网络操作。
func parseRecoverOptions(args []string, getenv func(string) string) (*recoverOptions, error) {
	fs := flag.NewFlagSet("recover", flag.ExitOnError)
	cacheDir := fs.String("cache-dir", defaultCacheDir(), "缓存根目录")
	accountKey := fs.String("account-key", "", "账户标识（默认由 BDUSS 派生）")
	bduss := fs.String("bduss", "", "BDUSS cookie（必填）")
	bdussFile := fs.String("bduss-file", "", "从文件读取 BDUSS（单行）")
	stoken := fs.String("stoken", "", "STOKEN（可选）")
	useCorePcs := fs.Bool("use-core-pcs", false, "使用 Core PCS API（需 -bduss + -stoken）")
	envFile := fs.String("env-file", "", "凭据文件路径（启动时读取 BDUSS/STOKEN）")
	fs.Parse(args)
	if *cacheDir == "" {
		*cacheDir = defaultCacheDir()
	}

	if *bduss == "" || *stoken == "" {
		b, s := loadCredsFromFile(envFile)
		if *bduss == "" && b != "" {
			*bduss = b
		}
		if *stoken == "" && s != "" {
			*stoken = s
		}
	}
	if *bduss == "" && *bdussFile != "" {
		if data, err := os.ReadFile(*bdussFile); err == nil {
			*bduss = strings.TrimSpace(string(data))
		} else {
			log.Printf("读取 -bduss-file %s 失败: %v", *bdussFile, err)
		}
	}
	if *bduss == "" {
		*bduss = getenv("BDFS_BDUSS")
	}
	if *stoken == "" {
		*stoken = getenv("BDFS_STOKEN")
	}
	if *bduss == "" {
		return nil, fmt.Errorf("错误: recover 需要 -bduss 参数（或 -bduss/-env-file/$BDFS_BDUSS）")
	}
	_, cacheDirResolved := resolveAccountDir(*cacheDir, *accountKey, *bduss)
	return &recoverOptions{
		cacheDir:   cacheDirResolved,
		bduss:      *bduss,
		stoken:     *stoken,
		useCorePCS: *useCorePcs,
	}, nil
}

func cmdRecover(args []string) {
	opts, err := parseRecoverOptions(args, os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// recover 会读改写 failed manifest 并删除 staging；必须与运行中的挂载实例互斥。
	lock, lockErr := fuse.AcquireInstanceLock(opts.cacheDir)
	if lockErr != nil {
		fmt.Fprintf(os.Stderr, "缓存目录正被挂载实例使用，请先卸载: %v\n", lockErr)
		os.Exit(1)
	}
	defer fuse.ReleaseInstanceLock(lock)

	entries, err := adapter.LoadFailedUploads(opts.cacheDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取失败上传清单失败: %v\n", err)
		os.Exit(1)
	}
	if len(entries) == 0 {
		fmt.Println("没有需要恢复的上传")
		return
	}

	var pcsClient adapter.PCSClient
	if opts.useCorePCS {
		pcsClient = adapter.NewPCSClient(appID, opts.bduss, opts.stoken, 0)
	} else {
		pcsClient = adapter.NewPanClient(opts.bduss, opts.stoken, 0)
	}
	dlinkCache := adapter.NewDlinkCache(30 * time.Minute)
	cloudFS := adapter.NewBaiduCloudFS(pcsClient, dlinkCache, "recover")
	stagingMgr := adapter.NewStagingManager(opts.cacheDir, true)
	uploadSess := adapter.NewUploadSession(pcsClient, stagingMgr)
	cloudFS.SetWriteSupport(stagingMgr, uploadSess)

	recovered, failed := recoverEntries(opts.cacheDir, entries, uploadSess.Upload, os.Stdout)
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "恢复完成：%d 成功，%d 失败\n", recovered, failed)
		os.Exit(1)
	}
}

type recoverUploadFunc func(ctx context.Context, localPath, remotePath string, size int64) (*adapter.UploadResult, error)

// recoverEntries 逐条恢复失败上传：本地缺失→删记录；尺寸不符→保留记录；
// 上传失败→更新错误并保留；成功→删记录与 staging 目录。
func recoverEntries(cacheDir string, entries []adapter.FailedUploadEntry, upload recoverUploadFunc, w io.Writer) (recovered, failed int) {
	fmt.Fprintln(w, "=== 恢复失败上传 ===")
	for _, e := range entries {
		remotePath, localPath := e.RemotePath, e.LocalPath
		fmt.Fprintf(w, "恢复 %s → %s ... ", localPath, remotePath)

		info, statErr := os.Stat(localPath)
		if statErr != nil {
			if !os.IsNotExist(statErr) {
				fmt.Fprintf(w, "跳过（无法读取本地暂存：%v，保留记录）\n", statErr)
				failed++
				continue
			}
			fmt.Fprintln(w, "跳过（本地暂存已不存在，移除记录）")
			_ = adapter.RemoveFailedUpload(cacheDir, remotePath)
			continue
		}
		// 失败可能发生在回填远端尾部阶段，此时 staging 只有半截；
		// 绝不能把半截文件当作完整文件上传，否则会截断远端原有内容。
		if e.Size > 0 && info.Size() != e.Size {
			fmt.Fprintf(w, "跳过（本地暂存不完整：%d/%d 字节，保留记录）\n", info.Size(), e.Size)
			failed++
			continue
		}

		_, upErr := upload(context.Background(), localPath, remotePath, info.Size())
		if upErr != nil {
			fmt.Fprintf(w, "失败（%v）\n", upErr)
			failed++
			e.Error = upErr.Error()
			_ = adapter.SaveFailedUpload(cacheDir, e)
			continue
		}

		fmt.Fprintln(w, "成功")
		recovered++
		_ = adapter.RemoveFailedUpload(cacheDir, remotePath)
		os.Remove(localPath)
		os.Remove(filepath.Dir(localPath))
	}

	fmt.Fprintf(w, "\n恢复完成: %d 成功, %d 失败\n", recovered, failed)
	return recovered, failed
}

// ============================================================
// bdfs refresh
// ============================================================

func cmdRefresh(args []string) {
	fs := flag.NewFlagSet("refresh", flag.ExitOnError)
	cacheDir := fs.String("cache-dir", defaultCacheDir(), "缓存根目录")
	accountKey := fs.String("account-key", "", "账户标识（默认读取 current）")
	path := fs.String("path", "", "要刷新的路径（空=全部缓存目录）")
	fs.Parse(args)
	if *cacheDir == "" {
		*cacheDir = defaultCacheDir()
	}
	if err := runRefresh(*cacheDir, *accountKey, *path, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// runRefresh 连接 running mount 的 Unix socket，发送刷新请求并输出结果。
func runRefresh(cacheDir, accountKey, path string, w io.Writer) error {
	_, cacheDirResolved := resolveAccountDir(cacheDir, accountKey, "")
	sockPath := filepath.Join(cacheDirResolved, "refresh.sock")
	conn, err := net.DialTimeout("unix", sockPath, 3*time.Second)
	if err != nil {
		return fmt.Errorf("无法连接挂载进程: %v\n请确认 bdfs mount 正在运行（socket: %s）", err, sockPath)
	}
	defer conn.Close()

	req := refreshRequest{Type: "refresh", Path: path}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return fmt.Errorf("发送请求失败: %v", err)
	}

	var resp refreshResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return fmt.Errorf("读取响应失败: %v", err)
	}
	if !resp.OK {
		return fmt.Errorf("刷新失败: %s", resp.Message)
	}
	fmt.Fprintln(w, resp.Message)
	return nil
}

// ============================================================
// 辅助函数
// ============================================================

func defaultCacheDir() string {
	return config.DefaultOptions().CacheDir
}

func formatSize(bytes int64) string {
	const (
		KB = 1024
		MB = 1024 * KB
		GB = 1024 * MB
	)
	switch {
	case bytes >= GB:
		return fmt.Sprintf("%.1f GB", float64(bytes)/float64(GB))
	case bytes >= MB:
		return fmt.Sprintf("%.1f MB", float64(bytes)/float64(MB))
	case bytes >= KB:
		return fmt.Sprintf("%.1f KB", float64(bytes)/float64(KB))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func formatSpeed(bps float64) string {
	const (
		KB = 1024
		MB = 1024 * KB
		GB = 1024 * MB
	)
	switch {
	case bps >= GB:
		return fmt.Sprintf("%.1f GB/s", bps/float64(GB))
	case bps >= MB:
		return fmt.Sprintf("%.1f MB/s", bps/float64(MB))
	case bps >= KB:
		return fmt.Sprintf("%.1f KB/s", bps/float64(KB))
	default:
		return fmt.Sprintf("%.0f B/s", bps)
	}
}

func parseSize(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func splitLines(s string) []string {
	var lines []string
	// 简单实现
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}
