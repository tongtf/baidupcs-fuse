package fuse

import (
	"context"
	"testing"
	"time"
)

type slowReader struct {
	started chan struct{}
	delay   time.Duration
	data    []byte
}

func (r *slowReader) ReadAt(ctx context.Context, off int64, size int) ([]byte, error) {
	if r.started != nil {
		select {
		case <-r.started:
		default:
			close(r.started)
		}
	}
	select {
	case <-time.After(r.delay):
		return r.data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (r *slowReader) Size() int64                  { return int64(len(r.data)) }
func (r *slowReader) FSID() int64                  { return 88 }
func (r *slowReader) Mtime() int64                 { return 0 }
func (r *slowReader) Reload(context.Context) error { return nil }
func (r *slowReader) Close() error                 { return nil }

func TestSingleflightCallerCancelDoesNotFailWaiter(t *testing.T) {
	opts := defaultOpts()
	opts.CacheDir = t.TempDir()
	opts.ReadBlockSize = 32
	ctx := newContext(opts, newMockFS())
	r := &slowReader{started: make(chan struct{}), delay: 150 * time.Millisecond, data: make([]byte, 32)}

	firstCtx, cancel := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() { _, err := ctx.readBlock(firstCtx, r, 0); firstDone <- err }()
	<-r.started
	cancel()

	secondDone := make(chan error, 1)
	go func() { _, err := ctx.readBlock(context.Background(), r, 0); secondDone <- err }()

	<-firstDone
	select {
	case err := <-secondDone:
		if err != nil {
			t.Errorf("healthy waiter failed after first caller cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter stuck")
	}
}
