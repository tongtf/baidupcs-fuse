package download

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCurlScript 记录 argv、从 stdin 读取 curl --config，并按两步流程返回 PCS 重定向
// 和 CDN 206 数据。用于验证 BDUSS/STOKEN 不进入 argv（B-03）。
const fakeCurlScript = `#!/bin/sh
log="${FAKE_CURL_LOG}"
stdinlog="${FAKE_CURL_STDIN}"
{
  echo "=== ARGV ==="
  for a in "$@"; do printf '%s\n' "$a"; done
} >> "$log"

cat >> "$stdinlog"

mode="data"
for a in "$@"; do
  case "$a" in
    *HTTP_CODE*) mode="pcs" ;;
  esac
done

if [ "$mode" = "pcs" ]; then
  printf 'HTTP/1.1 302 Found\r\n'
  printf 'Location: http://cdn.example/data\r\n'
  printf 'Connection: close\r\n\r\n'
  printf '\nHTTP_CODE 302\n'
  exit 0
fi

hdrpath=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-D" ]; then hdrpath="$a"; fi
  prev="$a"
done

range=""
for a in "$@"; do
  case "$a" in
    "Range: bytes="*) range="${a#Range: bytes=}" ;;
  esac
done

start="${range%%-*}"
end="${range##*-}"
len=$((end - start + 1))

if [ -n "$hdrpath" ]; then
  printf 'HTTP/1.1 206 Partial Content\r\n' > "$hdrpath"
  printf 'Content-Range: bytes %s-%s/100\r\n' "$start" "$end" >> "$hdrpath"
  printf 'Content-Length: %s\r\n\r\n' "$len" >> "$hdrpath"
fi

i=0
while [ "$i" -lt "$len" ]; do
  printf 'x'
  i=$((i + 1))
done
printf '\nBDFS_META 206 %s\n' "$len"
`

func installFakeCurl(t *testing.T) (argvLog, stdinLog string) {
	t.Helper()
	dir := t.TempDir()
	curlPath := filepath.Join(dir, "curl")
	if err := os.WriteFile(curlPath, []byte(fakeCurlScript), 0o755); err != nil {
		t.Fatalf("write fake curl: %v", err)
	}
	argvLog = filepath.Join(dir, "argv.log")
	stdinLog = filepath.Join(dir, "stdin.log")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_CURL_LOG", argvLog)
	t.Setenv("FAKE_CURL_STDIN", stdinLog)
	return argvLog, stdinLog
}

// 目的：BDUSS/STOKEN 通过 stdin 的 curl --config 传递，不能出现在 argv；两次 curl 调用都带 `--`。
func TestNoCredentialsInCurlArgv(t *testing.T) {
	argvLog, stdinLog := installFakeCurl(t)

	const secret = "SUPER_SECRET_TOKEN"
	s := NewScheduler(1, 5*time.Second, 5*time.Second)
	s.SetExtraHeaders(map[string]string{
		"Cookie": "BDUSS=" + secret + "; STOKEN=" + secret,
	})

	data, err := s.FetchRange(context.Background(), 1, "http://pcs.example/file", 0, 5)
	if err != nil {
		t.Fatalf("FetchRange: %v", err)
	}
	if string(data) != "xxxxx" {
		t.Fatalf("data = %q, want xxxxx", data)
	}

	argv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatalf("read argv log: %v", err)
	}
	if strings.Contains(string(argv), secret) {
		t.Fatalf("secret leaked into curl argv:\n%s", argv)
	}
	if got := strings.Count(string(argv), "=== ARGV ==="); got != 2 {
		t.Fatalf("recorded %d curl invocations, want 2:\n%s", got, argv)
	}
	if got := strings.Count(string(argv), "\n--\n"); got != 2 {
		t.Fatalf("expected `--` before URL in both invocations, got %d:\n%s", got, argv)
	}

	stdin, err := os.ReadFile(stdinLog)
	if err != nil {
		t.Fatalf("read stdin log: %v", err)
	}
	if !strings.Contains(string(stdin), "header =") || !strings.Contains(string(stdin), secret) {
		t.Fatalf("headers were not passed via stdin config:\n%s", stdin)
	}
}

// 目的：206 的 Content-Range 与请求一致时正常返回。
func TestFetchRange_ContentRangeValid(t *testing.T) {
	srv := fixedContentRangeServer(t, "bytes 2-4/6", "cde")
	defer srv.Close()

	s := NewScheduler(1, 5*time.Second, 5*time.Second)
	data, err := s.FetchRange(context.Background(), 1, srv.URL, 2, 3)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(data) != "cde" {
		t.Fatalf("data = %q, want cde", data)
	}
}

// 目的：206 的 Content-Range 起点/终点/缺失/格式错误都必须被拒绝，不能读错区间。
func TestFetchRange_ContentRangeMismatch(t *testing.T) {
	cases := []struct {
		name         string
		contentRange string
		body         string
	}{
		{"wrong-start", "bytes 0-2/6", "cde"},
		{"wrong-end", "bytes 2-5/6", "cde"},
		{"missing", "", "cde"},
		{"malformed", "bytes nope", "cde"},
		{"total-too-small", "bytes 2-4/4", "cde"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := fixedContentRangeServer(t, tc.contentRange, tc.body)
			defer srv.Close()

			s := NewScheduler(1, 5*time.Second, 5*time.Second)
			_, err := s.FetchRange(context.Background(), 1, srv.URL, 2, 3)
			if !errors.Is(err, ErrContentRangeMismatch) {
				t.Fatalf("err = %v, want ErrContentRangeMismatch", err)
			}
		})
	}
}

// fixedContentRangeServer 构造 PCS→CDN 服务，CDN 阶段固定返回给定的 Content-Range。
func fixedContentRangeServer(t *testing.T, contentRange, body string) *httptest.Server {
	t.Helper()
	var baseURL atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/cdn") {
			if contentRange != "" {
				w.Header().Set("Content-Range", contentRange)
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte(body))
			return
		}
		w.Header().Set("Location", baseURL.Load().(string)+"/cdn")
		w.WriteHeader(http.StatusFound)
	}))
	baseURL.Store(srv.URL)
	return srv
}

// 目的：200 fallback 返回的切片必须精确复制请求区间，不能持有整个响应体 backing array。
func TestFetchRange_HTTP200_CopiesExactRange(t *testing.T) {
	srv := newRangeServer(t, http.StatusOK, "abcdef", nil)
	defer srv.Close()

	s := NewScheduler(1, 5*time.Second, 5*time.Second)
	data, err := s.FetchRange(context.Background(), 1, srv.URL, 2, 3)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(data) != "cde" {
		t.Fatalf("data = %q, want cde", data)
	}
	if cap(data) > len(data)+16 {
		t.Fatalf("cap(data) = %d, want close to len %d (backing array not copied)", cap(data), len(data))
	}
}

// 目的：200 fallback 响应体超过上限时必须失败，避免小 Range 请求缓冲整个大文件。
func TestFetchRange_HTTP200_TooLarge(t *testing.T) {
	srv := newRangeServer(t, http.StatusOK, "abcdef", nil)
	defer srv.Close()

	s := NewScheduler(1, 5*time.Second, 5*time.Second)
	s.SetMaxHTTP200Body(4)
	_, err := s.FetchRange(context.Background(), 1, srv.URL, 0, 3)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}
}

// 目的：拒绝以 '-' 开头的 URL 和非 http/https scheme（B-26）。
func TestFetchRange_RejectsUnsafeURLs(t *testing.T) {
	s := NewScheduler(1, 5*time.Second, 5*time.Second)
	for _, dlink := range []string{
		"-http://evil.example/x",
		"file:///etc/passwd",
		"ftp://evil.example/x",
		"http://",
	} {
		if _, err := s.FetchRange(context.Background(), 1, dlink, 0, 5); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("dlink %q: err = %v, want ErrInvalidURL", dlink, err)
		}
	}
}

// 目的：PCS Location 指向 file:// 等非 http(s) 时必须拒绝，不能交给 curl。
func TestFetchRange_RejectsUnsafeLocation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "file:///etc/passwd")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	s := NewScheduler(1, 5*time.Second, 5*time.Second)
	if _, err := s.FetchRange(context.Background(), 1, srv.URL, 0, 5); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("err = %v, want ErrInvalidURL", err)
	}
}

// 目的：Shutdown 后重试循环立即停止，返回明确错误而不是继续烧重试（OCR-47）。
func TestFetchRange_ShutdownStopsRetrying(t *testing.T) {
	s := NewScheduler(1, 10*time.Second, 10*time.Second)
	s.Shutdown()

	start := time.Now()
	_, err := s.FetchRange(context.Background(), 1, "http://example.invalid/x", 0, 5)
	if !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("err = %v, want ErrShuttingDown", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("FetchRange took %v after shutdown; retries were not stopped", elapsed)
	}
}

// 目的：getFileSem 持有引用期间 CleanupFileSems 不能删除，保证同 fsID 始终同一信号量（B-14）。
func TestGetFileSemSurvivesCleanup(t *testing.T) {
	s := NewScheduler(1, time.Second, time.Second)
	ref1 := s.getFileSem(7)
	s.CleanupFileSems()
	ref2 := s.getFileSem(7)
	if ref1 != ref2 || ref1.sem != ref2.sem {
		t.Fatalf("getFileSem returned different semaphores across CleanupFileSems")
	}
	s.releaseFileSem(ref1)
	s.releaseFileSem(ref2)
	s.CleanupFileSems()
	if _, ok := s.fileSems.Load(int64(7)); ok {
		t.Fatalf("idle semaphore should be cleaned up after refs drop to zero")
	}
}

// 目的：FetchRange 结束后必须释放引用计数，空闲信号量才能被清理。
func TestFetchRange_ReleasesFileSem(t *testing.T) {
	srv := newRangeServer(t, http.StatusPartialContent, "hello", nil)
	defer srv.Close()

	s := NewScheduler(1, 5*time.Second, 5*time.Second)
	if _, err := s.FetchRange(context.Background(), 77, srv.URL, 0, 5); err != nil {
		t.Fatalf("FetchRange: %v", err)
	}
	s.CleanupFileSems()
	if _, ok := s.fileSems.Load(int64(77)); ok {
		t.Fatalf("FetchRange did not release per-file semaphore ref")
	}
}

// 目的：单文件内排队的 fetch 不能占着全局信号量阻塞其他文件（B-13）。
func TestFetchRange_PerFileSemDoesNotBlockOtherFiles(t *testing.T) {
	slowStarted := make(chan struct{})
	var startOnce sync.Once
	var baseURL atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dlinkA":
			w.Header().Set("Location", baseURL.Load().(string)+"/slow")
			w.WriteHeader(http.StatusFound)
		case "/dlinkB":
			w.Header().Set("Location", baseURL.Load().(string)+"/fast")
			w.WriteHeader(http.StatusFound)
		case "/slow":
			startOnce.Do(func() { close(slowStarted) })
			time.Sleep(900 * time.Millisecond)
			w.Header().Set("Content-Range", "bytes 0-4/5")
			w.Header().Set("Content-Length", "5")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("hello"))
		case "/fast":
			w.Header().Set("Content-Range", "bytes 0-4/5")
			w.Header().Set("Content-Length", "5")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("hello"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	baseURL.Store(srv.URL)

	s := NewScheduler(2, 10*time.Second, 10*time.Second) // 两个全局槽位
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var errA1, errA2, errB error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errA1 = s.FetchRange(ctx, 1, srv.URL+"/dlinkA", 0, 5)
	}()
	select {
	case <-slowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("slow fetch did not start")
	}

	// A2 与 A1 同文件：perFileCap=1，会排在文件信号量后。
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errA2 = s.FetchRange(ctx, 1, srv.URL+"/dlinkA", 0, 5)
	}()
	time.Sleep(100 * time.Millisecond) // 旧实现里 A2 已先占住全局槽位

	startB := time.Now()
	_, errB = s.FetchRange(ctx, 2, srv.URL+"/dlinkB", 0, 5)
	bElapsed := time.Since(startB)
	wg.Wait()

	if errA1 != nil || errA2 != nil || errB != nil {
		t.Fatalf("unexpected errors: A1=%v A2=%v B=%v", errA1, errA2, errB)
	}
	if bElapsed > 500*time.Millisecond {
		t.Fatalf("file B was blocked for %v behind a same-file queued fetch", bElapsed)
	}
}
