package adapter

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"baidupcs-fuse/mount"
)

// StagingManager 本地暂存管理器（PLAN-006: adapter/ 包，非 mount/）。
// Phase 1: sessions map 加 mutex（v2 并发安全）。
type StagingManager struct {
	mu          sync.RWMutex
	cacheDir    string // ~/.cache/baidupcs-fuse/uploads/<sha256(path)>/
	sessions    map[string]*writeSession
	enableWrite bool
}

type writeSession struct {
	path    string
	tmpFile *os.File
	tmpPath string
	mu      sync.Mutex // 保护 dirty/closed
	closed  bool
	dirty   bool
}

// NewStagingManager 创建暂存管理器。
func NewStagingManager(cacheDir string, enableWrite bool) *StagingManager {
	return &StagingManager{
		cacheDir:    cacheDir,
		sessions:    make(map[string]*writeSession),
		enableWrite: enableWrite,
	}
}

// Open 为 path 创建写 session。
// 每个句柄都有独立的唯一 staging 文件；同路径并发写由 FUSE 层的 inode writer
// 计数拦截。这里不能再按 path 拒绝第二次 Open：close(2) 返回与内核发送
// FLUSH/RELEASE 之间存在窗口，顺序 close→open 会被误判成并发写（EBUSY）。
// CacheDir 返回 staging 文件根目录（供失败上传记录等外部使用）。
func (m *StagingManager) CacheDir() string { return m.cacheDir }

func (m *StagingManager) Open(path string) (*writeSession, error) {
	if !m.enableWrite {
		return nil, mount.ErrWriteNotEnabled
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	// 创建 staging 目录（用户文件明文副本，仅当前用户可访问）
	_ = os.MkdirAll(filepath.Join(m.cacheDir, "uploads"), 0700)
	dir := m.stagingDir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("mkdir staging: %w", err)
	}
	_ = os.Chmod(dir, 0700)

	// 每次 session 使用唯一 staging 文件：固定 data.tmp 会在用户重新打开同一
	// 路径时截断旧失败上传的内容，而 failed manifest 仍指向该文件。
	tmpFile, err := os.CreateTemp(dir, "data-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create staging file: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = os.Chmod(tmpPath, 0600) // 纠正 umask/历史版本留下的宽权限文件

	s := &writeSession{
		path:    path,
		tmpFile: tmpFile,
		tmpPath: tmpPath,
	}
	m.sessions[path] = s
	return s, nil
}

// Write 写入数据到 session 的 staging 文件。
func (s *writeSession) Write(off int64, data []byte) error {
	n, err := s.tmpFile.WriteAt(data, off)
	if err != nil {
		return fmt.Errorf("staging write at %d: %w", off, err)
	}
	if n != len(data) {
		return fmt.Errorf("staging short write: %d != %d", n, len(data))
	}
	s.mu.Lock()
	s.dirty = true
	s.mu.Unlock()
	return nil
}

// Size 返回 staging 文件当前大小。
func (s *writeSession) Size() int64 {
	info, err := s.tmpFile.Stat()
	if err != nil {
		return 0
	}
	return info.Size()
}

// Path 返回 staging 文件路径。
func (s *writeSession) Path() string { return s.tmpPath }

// Sync 将 staging 文件刷盘。
func (s *writeSession) Sync() error { return s.tmpFile.Sync() }

// MarkDirty 标记有未提交修改。
func (s *writeSession) MarkDirty() {
	s.mu.Lock()
	s.dirty = true
	s.mu.Unlock()
}

// Close 关闭 session，返回 staging 文件路径。
func (s *writeSession) Close() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", fmt.Errorf("session already closed")
	}
	s.closed = true
	if err := s.tmpFile.Close(); err != nil {
		return "", fmt.Errorf("close staging file: %w", err)
	}
	return s.tmpPath, nil
}

// Remove 清理 session 的 staging 文件和目录。
func (s *writeSession) Remove() error {
	s.mu.Lock()
	if s.tmpFile != nil && !s.closed {
		s.tmpFile.Close()
		s.closed = true
	}
	s.mu.Unlock()
	if err := os.Remove(s.tmpPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	// 不删除父目录：并发的 Open 可能刚创建同名目录并准备 CreateTemp，
	// 在锁外 Remove(dir) 会让它得到 ENOENT。空目录由后续 CloseAndRemove 复用/忽略。
	return nil
}

// CloseAndRemove 关闭 session 并清理 staging 文件。
func (m *StagingManager) CloseAndRemove(path string) {
	m.mu.Lock()
	s, ok := m.sessions[path]
	if ok {
		delete(m.sessions, path)
	}
	m.mu.Unlock()
	if ok {
		s.Remove()
	}
}

// Detach 仅把 session 从活跃表移除，不关闭/删除 staging 文件。
// 用于 close 触发 Flush 成功提交后：允许顺序 reopen 创建新 session，同时旧
// writer 的 Close 仍能安全清理自己的文件。
func (m *StagingManager) Detach(s *writeSession) {
	if s == nil {
		return
	}
	m.mu.Lock()
	if m.sessions[s.path] == s {
		delete(m.sessions, s.path)
	}
	m.mu.Unlock()
}

// RemoveSession 关闭并删除指定 session；只有它仍是当前活跃 session 时才从表中移除，
// 避免旧 writer 的延迟 Close 误删同路径新 writer 的 staging。
func (m *StagingManager) RemoveSession(s *writeSession) {
	if s == nil {
		return
	}
	m.mu.Lock()
	if m.sessions[s.path] == s {
		delete(m.sessions, s.path)
	}
	m.mu.Unlock()
	_ = s.Remove()
}

// ClearSession 只清 session map，不删 staging 文件（上传失败保留场景）。
func (m *StagingManager) ClearSession(path string) {
	m.mu.Lock()
	delete(m.sessions, path)
	m.mu.Unlock()
}

// ReadFrom 从 staging 文件读取 [off, off+size)。
func (s *writeSession) ReadFrom(off int64, size int) ([]byte, error) {
	buf := make([]byte, size)
	n, err := s.tmpFile.ReadAt(buf, off)
	if err != nil && err != io.EOF {
		return nil, err
	}
	// staging 只有部分数据（例如刚 open 还没写、或只写了大洞后的尾段）时，
	// 返回已读字节 + nil，让调用方继续从远端 old version 回源/补零；
	// 这里若把 io.EOF 当错误，O_RDWR 打开后第一次读会直接 EIO。
	return buf[:n], nil
}

// Truncate 将 staging 文件截断到指定大小。
func (s *writeSession) Truncate(size int64) error {
	return s.tmpFile.Truncate(size)
}

// Reset 重置 staging 文件（truncate 到 0），用于覆写/O_TRUNC。
func (s *writeSession) Reset() error {
	s.mu.Lock()
	s.dirty = false
	s.mu.Unlock()
	return s.tmpFile.Truncate(0)
}

// Dirty reports whether the session has uncommitted writes.
func (s *writeSession) Dirty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dirty
}

// ClearDirty resets the dirty flag after successful upload.
func (s *writeSession) ClearDirty() {
	s.mu.Lock()
	s.dirty = false
	s.mu.Unlock()
}

// IsDirty reports whether path has uncommitted writes.
func (m *StagingManager) IsDirty(path string) bool {
	m.mu.RLock()
	s, ok := m.sessions[path]
	m.mu.RUnlock()
	if !ok {
		return false
	}
	return s.Dirty()
}

// stagingDir 返回 staging 文件的目录：CacheDir/uploads/<sha256(path)>/
func (m *StagingManager) stagingDir(path string) string {
	h := sha256.Sum256([]byte(path))
	return filepath.Join(m.cacheDir, "uploads", fmt.Sprintf("%x", h))
}

// HasSession 检查 path 是否有活跃写 session。
func (m *StagingManager) HasSession(path string) bool {
	m.mu.RLock()
	_, ok := m.sessions[path]
	m.mu.RUnlock()
	return ok
}

// TmpPath 获取 path 的 staging 文件路径。
func (m *StagingManager) TmpPath(path string) (string, bool) {
	m.mu.RLock()
	s, ok := m.sessions[path]
	m.mu.RUnlock()
	if !ok {
		return "", false
	}
	return s.tmpPath, true
}
