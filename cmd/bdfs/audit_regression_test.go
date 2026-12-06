package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baidupcs-fuse/adapter"
)

func TestRecoverStatErrorKeepsRecord(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, a); err != nil {
		t.Fatal(err)
	}
	entry := adapter.FailedUploadEntry{RemotePath: "/remote/f", LocalPath: a, Size: 4}
	if err := adapter.SaveFailedUpload(dir, entry); err != nil {
		t.Fatal(err)
	}
	entries, err := adapter.LoadFailedUploads(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries=%v err=%v", entries, err)
	}
	recovered, failed := recoverEntries(dir, entries, func(context.Context, string, string, int64) (*adapter.UploadResult, error) {
		t.Fatal("upload must not run for stat failure")
		return nil, nil
	}, io.Discard)
	if recovered != 0 || failed != 1 {
		t.Errorf("recovered=%d failed=%d, want 0/1", recovered, failed)
	}
	remaining, err := adapter.LoadFailedUploads(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 {
		t.Errorf("non-ENOENT stat error removed record (remaining=%d)", len(remaining))
	}
}

func TestUpdateEnvFilePreservesOtherKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".bdfs.env")
	original := "# comment\nBDUSS=old\nSTOKEN=old\nOTHER=keep\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateEnvFile(path, "newbduss", "newstoken"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{"# comment", "BDUSS=newbduss", "STOKEN=newstoken", "OTHER=keep"} {
		if !strings.Contains(got, want) {
			t.Errorf("env file missing %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "BDUSS=") != 1 || strings.Count(got, "STOKEN=") != 1 {
		t.Errorf("duplicate keys:\n%s", got)
	}
}

func TestCoreWriteGuard(t *testing.T) {
	_, err := prepareMount([]string{
		"-mount", t.TempDir(),
		"-bduss", "x",
		"-use-core-pcs",
		"-enable-write",
	}, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "真机验证") {
		t.Fatalf("expected core write guard error, got %v", err)
	}
}
