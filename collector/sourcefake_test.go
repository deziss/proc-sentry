package collector

import (
	"sync"
	"time"

	"github.com/prometheus/procfs"
)

// blockingSource blocks inside AllProcs, which is how a collection pass gets wedged in
// production: a readlink or read on a hung NFS/FUSE mount that never returns. Tests use
// it to prove that liveness notices a pass that never finishes, not just one that fails.
//
// Release must be closed exactly once. Callers are expected to drain it afterwards,
// because the wedged loop is still running and its goroutine outlives the test unless it
// is allowed to finish.
type blockingSource struct {
	inner     procSource
	block     chan struct{}
	entered   chan struct{}
	closeOnce sync.Once
}

func newBlockingSource(inner procSource) *blockingSource {
	return &blockingSource{
		inner:   inner,
		block:   make(chan struct{}),
		entered: make(chan struct{}, 1),
	}
}

func (b *blockingSource) FS() procfs.FS { return b.inner.FS() }

func (b *blockingSource) AllProcs() ([]procfs.Proc, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.block
	return b.inner.AllProcs()
}

// release unblocks every current and future call. Safe to call more than once, so tests
// can clean up defensively without coordinating with each other.
func (b *blockingSource) release() {
	b.closeOnce.Do(func() { close(b.block) })
}

// waitForEntry reports whether a pass reached AllProcs within d.
func (b *blockingSource) waitForEntry(d time.Duration) bool {
	select {
	case <-b.entered:
		return true
	case <-time.After(d):
		return false
	}
}

// slowSource finishes every pass but takes a fixed time. Unlike blockingSource it always
// makes progress, which is what distinguishes a slow node from a wedged one.
type slowSource struct {
	inner procSource
	delay time.Duration
}

func (s *slowSource) FS() procfs.FS { return s.inner.FS() }

func (s *slowSource) AllProcs() ([]procfs.Proc, error) {
	time.Sleep(s.delay)
	return s.inner.AllProcs()
}
