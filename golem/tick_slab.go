package golem

import (
	"sync"
	"sync/atomic"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/pb"
)

const (
	tickSlabInitialCap       = 128 * 1024
	tickSlabMaxPoolCap       = 4 * 1024 * 1024
	tickSlabInitialFramesCap = 32 * 1024
	tickSlabMaxFramesPoolCap = 256 * 1024
	tickSlabServerCacheCap   = 4
)

// tickSlab is a refcounted contiguous byte and frame-descriptor buffer holding
// one tick's serialized replication frames. The tick goroutine holds the
// initial reference and retains one reference per session batch queued from
// it; writePump releases each reference once the transport finishes writing
// the batch.
type tickSlab struct {
	refs   atomic.Int32
	buf    []byte
	frames []golemnet.SlabFrame
	free   chan *tickSlab // server-owned bounded reuse ring; avoids GC pool eviction
}

var tickSlabPool = sync.Pool{
	New: func() any {
		return &tickSlab{
			buf:    make([]byte, 0, tickSlabInitialCap),
			frames: make([]golemnet.SlabFrame, 0, tickSlabInitialFramesCap),
		}
	},
}

func acquireTickSlab() *tickSlab {
	s := tickSlabPool.Get().(*tickSlab)
	s.buf = s.buf[:0]
	s.frames = s.frames[:0]
	s.free = nil
	s.refs.Store(1)
	return s
}

func (s *Server) acquireTickSlab() *tickSlab {
	if s.slabFree == nil {
		s.slabFree = make(chan *tickSlab, tickSlabServerCacheCap)
	}
	select {
	case slab := <-s.slabFree:
		slab.buf = slab.buf[:0]
		slab.frames = slab.frames[:0]
		slab.refs.Store(1)
		return slab
	default:
		slab := acquireTickSlab()
		slab.free = s.slabFree
		return slab
	}
}

// finishEntity patches only the unpublished suffix. Earlier batches may
// already be reading the preceding bytes, even after an append reallocates.
func (s *tickSlab) finishEntity(start int) []byte {
	s.buf = pb.PatchFramedHeader(s.buf, start, serverMessageEntityField)
	return s.buf[start:len(s.buf):len(s.buf)]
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
	s.ReleaseN(1)
}

func (s *tickSlab) ReleaseN(n int32) {
	if n > 0 && s.refs.Add(-n) == 0 {
		if cap(s.buf) <= tickSlabMaxPoolCap && cap(s.frames) <= tickSlabMaxFramesPoolCap {
			s.buf = s.buf[:0]
			s.frames = s.frames[:0]
			if s.free != nil {
				select {
				case s.free <- s:
					return
				default:
				}
				s.free = nil
			}
			tickSlabPool.Put(s)
		}
	}
}
