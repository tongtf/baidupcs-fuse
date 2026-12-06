package adapter

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestWriter_TruncateShrinkGrowZeroFill(t *testing.T) {
	cases := []struct {
		name string
		ops  []int64
		want string
	}{
		{"shrink-then-grow", []int64{2, 6}, "AB\x00\x00\x00\x00"},
		{"truncate-zero-then-grow", []int64{0, 4}, "\x00\x00\x00\x00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mgr := NewStagingManager(t.TempDir(), true)
			sess, err := mgr.Open("/dir/f")
			if err != nil {
				t.Fatal(err)
			}
			reader := &closeTrackReader{data: []byte("ABCDEFGHIJ"), fsid: 42}
			w := &baiduRemoteWriter{
				session:    sess,
				uploadSess: NewUploadSession(newUploadRecorder(), mgr),
				path:       "/dir/f",
				stagingMgr: mgr,
				reader:     reader,
			}
			w.SetTargetSize(reader.Size())
			for _, size := range tc.ops {
				if err := w.Truncate(size); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(sess.Path())
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("after truncate(%v) committed %q, want %q", tc.ops, got, tc.want)
			}
		})
	}
}

func TestRemoveFailedUploadKeepingLiveStaging(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live.tmp")
	if err := os.WriteFile(live, []byte("live"), 0600); err != nil {
		t.Fatal(err)
	}
	entry := FailedUploadEntry{RemotePath: "/r", LocalPath: live, Size: 4}
	if err := SaveFailedUpload(dir, entry); err != nil {
		t.Fatal(err)
	}
	if err := RemoveFailedUploadKeeping(dir, "/r", live); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Errorf("live staging removed: %v", err)
	}
	entries, err := LoadFailedUploads(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("entries=%v err=%v", entries, err)
	}
}

func TestRemoveFailedUploadDeletesOldStaging(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.tmp")
	if err := os.WriteFile(old, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	entry := FailedUploadEntry{RemotePath: "/r", LocalPath: old, Size: 3}
	if err := SaveFailedUpload(dir, entry); err != nil {
		t.Fatal(err)
	}
	if err := RemoveFailedUpload(dir, "/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old staging not removed: %v", err)
	}
}
