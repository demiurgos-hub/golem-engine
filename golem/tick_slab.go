package golem

import (
	"sync"
	"sync/atomic"
)

const (
	tickSlabInitialCap = 128 * 1024
	tickSlabMaxPoolCap = 4 * 1024 * 1024
)

// tickSlab is a refcounted contiguous byte buffer holding one tick's serialized
// replication frames. The tick goroutine holds the initial reference and
// retains one reference per session batch queued from it; writePump releases
// each reference once the transport finishes writing the batch.
type tickSlab struct {
	refs atomic.Int32
	buf  []byte
}

var tickSlabPool = sync.Pool{
	New: func() any {
		return &tickSlab{buf: make([]byte, 0, tickSlabInitialCap)}
	},
}

func acquireTickSlab() *tickSlab {
	s := tickSlabPool.Get().(*tickSlab)
	s.buf = s.buf[:0]
	s.refs.Store(1)
	return s
}

func (s *tickSlab) Retain() {
	s.refs.Add(1)
}

func (s *tickSlab) RetainN(n int32) {
	if n > 0 {
		s.refs.Add(n)
	}
}

func (s *tickSlab) Release() {
	if s.refs.Add(-1) == 0 {
		if cap(s.buf) <= tickSlabMaxPoolCap {
			s.buf = s.buf[:0]
			tickSlabPool.Put(s)
		}
	}
}

func (s *tickSlab) ReleaseN(n int32) {
	if n > 0 && s.refs.Add(-n) == 0 {
		if cap(s.buf) <= tickSlabMaxPoolCap {
			s.buf = s.buf[:0]
			tickSlabPool.Put(s)
		}
	}
}
