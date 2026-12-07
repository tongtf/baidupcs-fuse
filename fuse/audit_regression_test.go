package fuse

import (
	"context"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"baidupcs-fuse/mount"

	"github.com/hanwen/go-fuse/v2/fuse"
)

type auditMutatingFS struct {
	*mockCloudFS
	mkdirs, removes, renames int
}

func (m *auditMutatingFS) Mkdir(ctx context.Context, path string) error {
	m.mkdirs++
	return nil
}
func (m *auditMutatingFS) Remove(ctx context.Context, paths ...string) error {
	m.removes++
	return nil
}
func (m *auditMutatingFS) Rename(ctx context.Context, from, to string) error {
	m.renames++
	return nil
}

func TestReadOnlyMountRejectsMutations(t *testing.T) {
	cloud := &auditMutatingFS{mockCloudFS: newMockFS()}
	cloud.addFile("/f", 10)
	root, ctx := newHandlerFSContext(t, cloud)
	ctx.opts.EnableWrite = false

	if errno := ctx.removePath(context.Background(), "/f", false); errno != syscall.EROFS {
		t.Errorf("unlink errno=%v, want EROFS", errno)
	}
	if errno := ctx.renamePath(context.Background(), "/f", "/g", "/", "/"); errno != syscall.EROFS {
		t.Errorf("rename errno=%v, want EROFS", errno)
	}
	if _, errno := ctx.mkdirChild(context.Background(), root.EmbeddedInode(), "/", "newdir", 0755, &fuse.EntryOut{}); errno != syscall.EROFS {
		t.Errorf("mkdir errno=%v, want EROFS", errno)
	}
	if cloud.mkdirs+cloud.removes+cloud.renames != 0 {
		t.Errorf("read-only mount reached cloud: mkdir=%d remove=%d rename=%d", cloud.mkdirs, cloud.removes, cloud.renames)
	}
	if got := mountOptions(ctx.opts); len(got) != 1 || got[0] != "ro" {
		t.Errorf("mountOptions=%v, want [ro]", got)
	}
}

func TestGetattrKeepsDirtySizeDuringWrite(t *testing.T) {
	cloud := newMockFS()
	cloud.addFile("/f", 0)
	opts := defaultOpts()
	opts.CacheDir = t.TempDir()
	ctx := newContext(opts, cloud)
	ctx.rootInode = nil
	n := &fileNode{fs: ctx, path: "/f", entry: &mount.RemoteEntry{FSID: 1, Path: "/f", Name: "f", Size: 3, Mode: 0644}, entryAt: time.Now().Add(-time.Hour)}
	n.writers = map[*writeFileHandle]struct{}{&writeFileHandle{}: {}}

	var out fuse.AttrOut
	if errno := n.Getattr(context.Background(), nil, &out); errno != 0 {
		t.Fatalf("getattr errno=%v", errno)
	}
	if out.Attr.Size != 3 {
		t.Errorf("getattr during active write size=%d, want 3", out.Attr.Size)
	}
}

func TestGetattrUncommittedNewFileNoENOENT(t *testing.T) {
	cloud := newMockFS()
	opts := defaultOpts()
	opts.CacheDir = t.TempDir()
	ctx := newContext(opts, cloud)
	ctx.rootInode = nil
	n := &fileNode{fs: ctx, path: "/new", entry: &mount.RemoteEntry{FSID: 9, Path: "/new", Name: "new", Size: 5, Mode: 0644}, entryAt: time.Now().Add(-time.Hour)}
	n.writers = map[*writeFileHandle]struct{}{&writeFileHandle{}: {}}

	var out fuse.AttrOut
	if errno := n.Getattr(context.Background(), nil, &out); errno != 0 {
		t.Errorf("getattr uncommitted new file errno=%v, want 0", errno)
	}
	if out.Attr.Size != 5 {
		t.Errorf("size=%d, want 5", out.Attr.Size)
	}
}

func TestSetattrModeAndMtimeNow(t *testing.T) {
	opts := defaultOpts()
	opts.CacheDir = t.TempDir()
	ctx := newContext(opts, newMockFS())
	ctx.rootInode = nil
	n := &fileNode{fs: ctx, path: "/f", entry: &mount.RemoteEntry{FSID: 1, Path: "/f", Name: "f", Size: 10, MtimeSec: 12345, Mode: 0644}, entryAt: time.Now()}

	in := &fuse.SetAttrIn{}
	in.Valid = fuse.FATTR_MODE
	in.Mode = 0600
	var out fuse.AttrOut
	if errno := n.Setattr(context.Background(), nil, in, &out); errno != 0 {
		t.Fatalf("chmod errno=%v", errno)
	}
	if out.Attr.Mode&0777 != 0600 {
		t.Errorf("chmod mode=%04o, want 0600", out.Attr.Mode&0777)
	}

	in2 := &fuse.SetAttrIn{}
	in2.Valid = fuse.FATTR_MTIME | fuse.FATTR_MTIME_NOW
	if errno := n.Setattr(context.Background(), nil, in2, &out); errno != 0 {
		t.Fatalf("utimensat errno=%v", errno)
	}
	if out.Attr.Mtime == 0 || out.Attr.Mtime == 12345 {
		t.Errorf("UTIME_NOW mtime=%d, want current time", out.Attr.Mtime)
	}
}

func TestRmdirLocalChildReturnsENOTEMPTY(t *testing.T) {
	cloud := newMockFS()
	cloud.addDir("/d", nil)
	root, ctx := newHandlerFSContext(t, cloud)
	_, dirInode := attachDir(t, ctx, root.EmbeddedInode(), "d", "/d")
	attachFile(t, ctx, dirInode, "x", "/d/x", &mount.RemoteEntry{FSID: 9, Path: "/d/x", Name: "x", Size: 1, Mode: 0644})

	if errno := root.Rmdir(context.Background(), "d"); errno != syscall.ENOTEMPTY {
		t.Errorf("rmdir errno=%v, want ENOTEMPTY", errno)
	}
}

// 目的：已 lookup 但为空的目录必须能删除；旧实现把“目录 inode 存在”误判为 ENOTEMPTY。
func TestRmdirEmptyLocalDirSucceeds(t *testing.T) {
	cloud := newMockFS()
	cloud.addDir("/d", nil)
	root, ctx := newHandlerFSContext(t, cloud)
	attachDir(t, ctx, root.EmbeddedInode(), "d", "/d")

	if errno := root.Rmdir(context.Background(), "d"); errno != 0 {
		t.Fatalf("rmdir empty looked-up dir errno=%v, want 0", errno)
	}
}

// 目的：所有 inode 属性必须使用挂载用户 UID/GID，否则非 root 用户会因 0:0 被内核拒绝写操作。
func TestGetattrAndLookupUseMountOwner(t *testing.T) {
	cloud := newMockFS()
	cloud.addFile("/f.txt", 1)
	root, ctx := newHandlerFSContext(t, cloud)
	wantUID := uint32(os.Geteuid())
	wantGID := uint32(os.Getegid())

	var rootAttr fuse.AttrOut
	if errno := root.Getattr(context.Background(), nil, &rootAttr); errno != 0 {
		t.Fatalf("root.Getattr errno=%v", errno)
	}
	if rootAttr.Attr.Uid != wantUID || rootAttr.Attr.Gid != wantGID {
		t.Fatalf("root owner=%d:%d, want %d:%d", rootAttr.Attr.Uid, rootAttr.Attr.Gid, wantUID, wantGID)
	}

	var entry fuse.EntryOut
	if _, errno := root.Lookup(context.Background(), "f.txt", &entry); errno != 0 {
		t.Fatalf("Lookup errno=%v", errno)
	}
	if entry.Attr.Uid != wantUID || entry.Attr.Gid != wantGID {
		t.Fatalf("lookup owner=%d:%d, want %d:%d", entry.Attr.Uid, entry.Attr.Gid, wantUID, wantGID)
	}

	_, dirInode := attachDir(t, ctx, root.EmbeddedInode(), "d", "/d")
	dn := &dirNode{fs: ctx, path: "/d"}
	_ = dirInode
	var dirAttr fuse.AttrOut
	if errno := dn.Getattr(context.Background(), nil, &dirAttr); errno != 0 {
		t.Fatalf("dir.Getattr errno=%v", errno)
	}
	if dirAttr.Attr.Uid != wantUID || dirAttr.Attr.Gid != wantGID {
		t.Fatalf("dir owner=%d:%d, want %d:%d", dirAttr.Attr.Uid, dirAttr.Attr.Gid, wantUID, wantGID)
	}
}

func TestStatfsOnSubdir(t *testing.T) {
	root, ctx := newHandlerFSContext(t, newMockFS())
	_, dirInode := attachDir(t, ctx, root.EmbeddedInode(), "d", "/d")
	n, ok := dirInode.Operations().(*dirNode)
	if !ok {
		t.Fatalf("unexpected ops %T", dirInode.Operations())
	}
	var out fuse.StatfsOut
	if errno := n.Statfs(context.Background(), &out); errno != 0 {
		t.Fatalf("statfs errno=%v", errno)
	}
	if out.Blocks == 0 {
		t.Error("subdir statfs returned zero blocks")
	}
}

func TestRenameWhiteoutRejected(t *testing.T) {
	opts := defaultOpts()
	opts.CacheDir = t.TempDir()
	ctx := newContext(opts, newMockFS())
	if errno := ctx.checkRenameFlags(context.Background(), "/b", renameWhiteout); errno != syscall.EINVAL {
		t.Errorf("whiteout errno=%v, want EINVAL", errno)
	}
}

func TestRenameWaitsForCommitLock(t *testing.T) {
	opts := defaultOpts()
	opts.CacheDir = t.TempDir()
	ctx := newContext(opts, newMockFS())
	ctx.renameMu.RLock()
	done := make(chan struct{})
	go func() {
		_ = ctx.renamePath(context.Background(), "/a", "/b", "/", "/")
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("rename did not wait for commit read lock")
	case <-time.After(100 * time.Millisecond):
	}
	ctx.renameMu.RUnlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("rename did not complete after releasing lock")
	}
}

type auditBlockingWriter struct {
	lifecycleWriter
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *auditBlockingWriter) Close(ctx context.Context) error {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return nil
}

type auditCommitFS struct {
	*mockCloudFS
	mu    sync.Mutex
	calls int
	w     *auditBlockingWriter
}

func (f *auditCommitFS) CreateWriter(ctx context.Context, path string) (mount.RemoteWriter, error) {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	if n == 1 {
		return f.w, nil
	}
	return &lifecycleWriter{}, nil
}

func TestOpenWaitsDuringCommit(t *testing.T) {
	w := &auditBlockingWriter{started: make(chan struct{}), release: make(chan struct{})}
	cloud := &auditCommitFS{mockCloudFS: newMockFS(), w: w}
	cloud.files["/f"] = &mount.RemoteEntry{FSID: 1, Path: "/f", Name: "f", Size: 0}
	opts := defaultOpts()
	opts.CacheDir = t.TempDir()
	ctx := newContext(opts, cloud)
	node := &fileNode{fs: ctx, path: "/f", entry: &mount.RemoteEntry{FSID: 1, Path: "/f", Name: "f", Size: 0}}

	h, _, errno := node.openAt(context.Background(), "/f", syscall.O_WRONLY)
	if errno != 0 {
		t.Fatalf("first open errno=%v", errno)
	}
	released := make(chan struct{})
	go func() {
		_ = node.Release(context.Background(), h)
		close(released)
	}()
	<-w.started

	openDone := make(chan syscall.Errno, 1)
	go func() {
		_, _, errno := node.openAt(context.Background(), "/f", syscall.O_WRONLY)
		openDone <- errno
	}()
	select {
	case errno := <-openDone:
		t.Fatalf("second open returned early errno=%v, want wait for commit", errno)
	case <-time.After(100 * time.Millisecond):
	}
	close(w.release)
	<-released
	select {
	case errno := <-openDone:
		if errno != 0 {
			t.Errorf("second open after commit errno=%v, want 0", errno)
		}
	case <-time.After(time.Second):
		t.Fatal("second open did not resume after commit")
	}
}

func TestENOTEMPTYMappingPreserved(t *testing.T) {
	if got := mount.BaiduErrorToErrno(syscall.ENOTEMPTY); got != syscall.ENOTEMPTY {
		t.Errorf("ENOTEMPTY mapped to %v", got)
	}
}
