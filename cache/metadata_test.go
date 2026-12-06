package cache

import (
	"baidupcs-fuse/mount"
	"sync"
	"testing"
	"time"
)

func TestMetadataCache_GetSet(t *testing.T) {
	c := NewMetadataCache("test", 30*time.Second, 60*time.Second, 5*time.Second)
	entry := &mount.RemoteEntry{FSID: 1, Path: "/a.txt", Size: 100}
	c.Set("/a.txt", entry)
	got, ok := c.Get("/a.txt")
	if !ok {
		t.Fatal("expected hit")
	}
	if got.FSID != 1 || got.Size != 100 {
		t.Errorf("entry = %+v, want FSID=1 Size=100", got)
	}
}

func TestMetadataCache_Miss(t *testing.T) {
	c := NewMetadataCache("test", 30*time.Second, 60*time.Second, 5*time.Second)
	_, ok := c.Get("/nope")
	if ok {
		t.Error("expected miss")
	}
}

func TestMetadataCache_FileTTL_Expires(t *testing.T) {
	c := NewMetadataCache("test", 10*time.Millisecond, 60*time.Second, 5*time.Second)
	c.Set("/a.txt", &mount.RemoteEntry{FSID: 1})
	time.Sleep(15 * time.Millisecond)
	_, ok := c.Get("/a.txt")
	if ok {
		t.Error("expected expired")
	}
}

func TestMetadataCache_DirTTL_Expires(t *testing.T) {
	c := NewMetadataCache("test", 30*time.Second, 10*time.Millisecond, 5*time.Second)
	c.SetDir("/docs", []*mount.RemoteEntry{{FSID: 1}})
	time.Sleep(15 * time.Millisecond)
	_, ok := c.GetDir("/docs")
	if ok {
		t.Error("expected expired")
	}
}

func TestMetadataCache_NegativeTTL(t *testing.T) {
	c := NewMetadataCache("test", 30*time.Second, 60*time.Second, 50*time.Millisecond)
	// 第一次 miss 不写负缓存（由调用方决定），连续 miss 都返回 false
	_, ok1 := c.Get("/never")
	_, ok2 := c.Get("/never")
	if ok1 || ok2 {
		t.Error("expected both misses")
	}
}

func TestMetadataCache_Invalidate(t *testing.T) {
	c := NewMetadataCache("test", 30*time.Second, 60*time.Second, 5*time.Second)
	c.Set("/a.txt", &mount.RemoteEntry{FSID: 1})
	c.Invalidate("/a.txt")
	_, ok := c.Get("/a.txt")
	if ok {
		t.Error("expected invalidation")
	}
}

func TestMetadataCache_InvalidateDir(t *testing.T) {
	c := NewMetadataCache("test", 30*time.Second, 60*time.Second, 5*time.Second)
	c.SetDir("/docs", []*mount.RemoteEntry{{FSID: 1}})
	c.InvalidateDir("/docs")
	_, ok := c.GetDir("/docs")
	if ok {
		t.Error("expected invalidation")
	}
}

func TestMetadataCache_InvalidateParent(t *testing.T) {
	c := NewMetadataCache("test", 30*time.Second, 60*time.Second, 5*time.Second)
	c.SetDir("/a/b", []*mount.RemoteEntry{{FSID: 1}})
	c.InvalidateParent("/a/b/c") // parent = /a/b
	_, ok := c.GetDir("/a/b")
	if ok {
		t.Error("expected parent invalidation")
	}
}

func TestMetadataCache_Concurrent(t *testing.T) {
	c := NewMetadataCache("test", 30*time.Second, 60*time.Second, 5*time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				path := "/file" + string(rune('A'+i)) + string(rune('0'+j%10))
				c.Set(path, &mount.RemoteEntry{FSID: int64(i*100 + j)})
				c.Get(path)
			}
		}(i)
	}
	wg.Wait()
}

// TestInvalidatePrefixRoot InvalidatePrefix("/") 必须失效整棵树；尾斜杠应与无尾斜杠等价。
func TestInvalidatePrefixRoot(t *testing.T) {
	c := NewMetadataCache("acct", time.Minute, time.Minute, time.Minute)
	c.Set("/a", &mount.RemoteEntry{FSID: 1})
	c.Set("/a/b", &mount.RemoteEntry{FSID: 2})
	c.SetDir("/a", []*mount.RemoteEntry{{FSID: 1}})
	c.SetDir("/a/b", []*mount.RemoteEntry{{FSID: 2}})
	c.SetNegative("/a/missing")

	c.InvalidatePrefix("/")
	if len(c.entries) != 0 || len(c.dirs) != 0 || len(c.negative) != 0 {
		t.Fatalf("根路径未失效整棵树: entries=%d dirs=%d negative=%d",
			len(c.entries), len(c.dirs), len(c.negative))
	}

	// 尾斜杠必须与无尾斜杠等价。
	c.Set("/dir", &mount.RemoteEntry{FSID: 3})
	c.Set("/dir/a", &mount.RemoteEntry{FSID: 4})
	c.SetDir("/dir", []*mount.RemoteEntry{{FSID: 3}})
	c.SetDir("/dir/sub", []*mount.RemoteEntry{{FSID: 4}})
	c.SetNegative("/dir/missing")
	c.InvalidatePrefix("/dir/")
	if _, ok := c.Get("/dir"); ok {
		t.Fatal("/dir 应被失效")
	}
	if _, ok := c.Get("/dir/a"); ok {
		t.Fatal("/dir/a 应被失效")
	}
	if _, ok := c.GetDir("/dir/sub"); ok {
		t.Fatal("/dir/sub 应被失效")
	}
	if c.GetNegative("/dir/missing") {
		t.Fatal("负缓存应被失效")
	}
}
