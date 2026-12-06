package cache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestDiskCache_LoadManifestNilBlocks 防御：manifest JSON 无 "blocks" 字段时不应 panic。
func TestDiskCache_LoadManifestNilBlocks(t *testing.T) {
	dir := t.TempDir()
	blocksDir := filepath.Join(dir, "blocks")
	os.MkdirAll(blocksDir, 0755)

	// 写入一个没有 "blocks" 字段的 manifest
	manifest := []byte(`{"v":1}`)
	os.WriteFile(filepath.Join(blocksDir, "manifest.json"), manifest, 0644)

	// 不应 panic
	dc := NewDiskCache(dir, 100*1024*1024)
	defer dc.Close()

	// Put 应正常工作
	key := BlockKey{AccountID: "test", FSID: 1, Size: 100, MtimeSec: 1, Offset: 0}
	dc.Put(key, []byte("data"))

	got, ok := dc.Get(key)
	if !ok {
		t.Fatal("Get returned false after nil-blocks manifest recovery")
	}
	if string(got) != "data" {
		t.Fatalf("got %q, want %q", got, "data")
	}
}

// TestDiskCache_LoadManifestEmptyJson 空 JSON 对象。
func TestDiskCache_LoadManifestEmptyJson(t *testing.T) {
	dir := t.TempDir()
	blocksDir := filepath.Join(dir, "blocks")
	os.MkdirAll(blocksDir, 0755)

	os.WriteFile(filepath.Join(blocksDir, "manifest.json"), []byte(`{}`), 0644)

	dc := NewDiskCache(dir, 100*1024*1024)
	defer dc.Close()

	if dc.Size() != 0 {
		t.Fatalf("Size=%d, want 0", dc.Size())
	}

	key := BlockKey{AccountID: "test", FSID: 1, Size: 100, MtimeSec: 1, Offset: 0}
	dc.Put(key, []byte("data"))
	if dc.Size() != 4 {
		t.Fatalf("Size=%d, want 4", dc.Size())
	}
}

// TestDiskCacheReloadEvicts 重启时配额调小后，加载完必须立即淘汰到 maxSize 以下。
func TestDiskCacheReloadEvicts(t *testing.T) {
	dir := t.TempDir()
	key := BlockKeyFromPath("acct", 1, 600*1024, 1, 0)

	dc1 := NewDiskCache(dir, 1024*1024)
	dc1.Put(key, make([]byte, 600*1024))
	dc1.Close()

	dc2 := NewDiskCache(dir, 100*1024)
	defer dc2.Close()

	if got := dc2.Size(); got > 100*1024 {
		t.Fatalf("Size=%d, want <= %d after reload eviction", got, 100*1024)
	}
	if _, ok := dc2.Get(key); ok {
		t.Fatal("超配额块应在加载后被淘汰")
	}
}

// TestDiskCache_LoadManifestRejectsUnknownVersion 未知 manifest 版本必须重建索引并清理孤儿块。
func TestDiskCache_LoadManifestRejectsUnknownVersion(t *testing.T) {
	dir := t.TempDir()
	key := BlockKeyFromPath("acct", 1, 10, 1, 0)

	dc1 := NewDiskCache(dir, 0)
	dc1.Put(key, []byte("payload"))
	dc1.Close()

	manifestPath := filepath.Join(dir, "blocks", "manifest.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m DiskManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	m.Version = 999
	raw, err = json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if err := os.WriteFile(manifestPath, raw, 0600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	dc2 := NewDiskCache(dir, 0)
	defer dc2.Close()
	if len(dc2.manifest) != 0 || dc2.Size() != 0 {
		t.Fatalf("未知版本应重建空索引: manifest=%d size=%d", len(dc2.manifest), dc2.Size())
	}
}

// TestDiskCache_CleanupManifestTempFiles 启动对账必须清理 saveManifest 残留的 .manifest-* 临时文件。
func TestDiskCache_CleanupManifestTempFiles(t *testing.T) {
	cacheDir := t.TempDir()
	blocksDir := filepath.Join(cacheDir, "blocks")
	if err := os.MkdirAll(blocksDir, 0700); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(blocksDir, ".manifest-orphan")
	if err := os.WriteFile(tmp, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}

	dc := NewDiskCache(cacheDir, 0)
	defer dc.Close()

	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf(".manifest-* 临时文件未被清理: %v", err)
	}
}

// replaceBlockFileWithNonEmptyDir 把块文件替换为非空目录，让 os.Remove 返回非 ENOENT 错误。
func replaceBlockFileWithNonEmptyDir(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove block file: %v", err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatalf("mkdir block path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "child"), []byte("x"), 0600); err != nil {
		t.Fatalf("write child: %v", err)
	}
}

// TestDiskCache_GetRemoveFailureKeepsAccounting 坏块删除失败时不能扣容量、不能删 manifest。
func TestDiskCache_GetRemoveFailureKeepsAccounting(t *testing.T) {
	dc := NewDiskCache(t.TempDir(), 0)
	defer dc.Close()
	key := BlockKeyFromPath("acct", 1, 10, 1, 0)
	dc.Put(key, []byte("abcd"))
	replaceBlockFileWithNonEmptyDir(t, dc.blockPathFor(key))

	before := dc.Size()
	if _, ok := dc.Get(key); ok {
		t.Fatal("坏块必须当 miss")
	}
	if got := dc.Size(); got != before {
		t.Fatalf("删除失败后 Size=%d, want %d", got, before)
	}
	if _, ok := dc.manifest[key.String()]; !ok {
		t.Fatal("删除失败后必须保留 manifest 记账")
	}
}

// TestDiskCache_EvictRemoveFailureKeepsAccounting 淘汰删除失败时保留该块记账。
func TestDiskCache_EvictRemoveFailureKeepsAccounting(t *testing.T) {
	dc := NewDiskCache(t.TempDir(), 0)
	defer dc.Close()
	key := BlockKeyFromPath("acct", 1, 10, 1, 0)
	dc.Put(key, []byte("abcd"))
	replaceBlockFileWithNonEmptyDir(t, dc.blockPathFor(key))

	before := dc.Size()
	dc.mu.Lock()
	dc.evictLocked(before)
	dc.mu.Unlock()

	if got := dc.Size(); got != before {
		t.Fatalf("淘汰删除失败后 Size=%d, want %d", got, before)
	}
	if _, ok := dc.manifest[key.String()]; !ok {
		t.Fatal("淘汰删除失败后必须保留 manifest 记账")
	}
}

// TestDiskCache_InvalidateFSIDRemoveFailureKeepsAccounting 按 fsID 删除失败时保留记账。
func TestDiskCache_InvalidateFSIDRemoveFailureKeepsAccounting(t *testing.T) {
	dc := NewDiskCache(t.TempDir(), 0)
	defer dc.Close()
	key := BlockKeyFromPath("acct", 1, 10, 1, 0)
	dc.Put(key, []byte("abcd"))
	replaceBlockFileWithNonEmptyDir(t, dc.blockPathFor(key))

	before := dc.Size()
	dc.InvalidateFSID("acct", 1)

	if got := dc.Size(); got != before {
		t.Fatalf("fsID 删除失败后 Size=%d, want %d", got, before)
	}
	if _, ok := dc.manifest[key.String()]; !ok {
		t.Fatal("fsID 删除失败后必须保留 manifest 记账")
	}
}

// TestDiskCache_Invalidate 删除单个 key：成功时扣容量，失败时保留记账。
func TestDiskCache_Invalidate(t *testing.T) {
	dc := NewDiskCache(t.TempDir(), 0)
	defer dc.Close()

	k1 := BlockKeyFromPath("acct", 1, 10, 1, 0)
	k2 := BlockKeyFromPath("acct", 1, 10, 1, 1024)
	dc.Put(k1, []byte("aaaa"))
	dc.Put(k2, []byte("bbbb"))

	dc.Invalidate(k1)
	if _, ok := dc.Get(k1); ok {
		t.Fatal("k1 应被删除")
	}
	if got, ok := dc.Get(k2); !ok || string(got) != "bbbb" {
		t.Fatalf("k2 不应受影响: got=%q ok=%v", got, ok)
	}
	if got := dc.Size(); got != 4 {
		t.Fatalf("Size=%d, want 4", got)
	}

	// 删除失败：保留 manifest 与容量记账。
	replaceBlockFileWithNonEmptyDir(t, dc.blockPathFor(k2))
	before := dc.Size()
	dc.Invalidate(k2)
	if got := dc.Size(); got != before {
		t.Fatalf("Invalidate 删除失败后 Size=%d, want %d", got, before)
	}
	if _, ok := dc.manifest[k2.String()]; !ok {
		t.Fatal("Invalidate 删除失败后必须保留 manifest 记账")
	}
}

// TestReadBlockCacheKeyIncludesBlockSize 不同 BlockSize 必须生成不同 key 与磁盘路径。
func TestReadBlockCacheKeyIncludesBlockSize(t *testing.T) {
	k16 := BlockKeyFromPath("acct", 1, 100, 1, 0)
	k16.BlockSize = 16
	k32 := BlockKeyFromPath("acct", 1, 100, 1, 0)
	k32.BlockSize = 32

	if k16.String() == k32.String() {
		t.Fatal("不同 BlockSize 的 BlockKey.String() 不能相同")
	}
	if keyPath(k16) == keyPath(k32) {
		t.Fatal("不同 BlockSize 的 keyPath 不能相同")
	}

	dc := NewDiskCache(t.TempDir(), 0)
	defer dc.Close()
	dc.Put(k16, []byte("sixteen"))
	dc.Put(k32, []byte("thirty-two"))

	if got, ok := dc.Get(k16); !ok || string(got) != "sixteen" {
		t.Fatalf("k16=(%q,%v), want sixteen,true", got, ok)
	}
	if got, ok := dc.Get(k32); !ok || string(got) != "thirty-two" {
		t.Fatalf("k32=(%q,%v), want thirty-two,true", got, ok)
	}
}
