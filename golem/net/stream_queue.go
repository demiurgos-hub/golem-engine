package net

import (
	"sync"
	"sync/atomic"
)

// Releaser owns storage submitted to a stream or datagram queue. Each submission
// releases its reference once after writing a stream batch, encoding a datagram,
// or discarding the submission. Release may run on a session handler, so it
// must not wait for that handler to finish.
type Releaser interface {
	Release()
}

// SlabFrame identifies one pre-wrapped frame inside a shared refcounted byte
// slab using pointer-free offsets so enqueueing batches incurs zero GC write
// barriers and zero slice-header copies.
type SlabFrame struct {
	Off uint32
	Len uint32
}

type streamBatch struct {
	slab       []byte
	slabFrames []SlabFrame
	owner      Releaser
	frames     [][]byte
	inline     []byte
}

// streamQueue is a bounded FIFO ring buffer (cap sendBufSize) that recycles
// per-slot [][]byte headers, pointer-free SlabFrame slices, and inline
// single-frame byte slices so steady-state replication and stream events
// allocate zero heap memory. The common single pending batch lives right
// after the ring bookkeeping. Only a backlogged connection grows a ring.
type streamQueue struct {
	mu          sync.Mutex
	ring        []streamBatch
	head        int32
	tail        int32
	count       int32
	countAtomic atomic.Int32
	closed      bool
	first       [1]streamBatch
}

// streamPumpScratch holds writePump-only scratch buffers kept off the hot
// producer cache line.
type streamPumpScratch struct {
	batch  streamBatch
	frames [][]byte // reused exclusively by writePump for SlabFrame reconstruction
}

func (q *streamQueue) len() int {
	return int(q.countAtomic.Load())
}

func (q *streamQueue) markClosed() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
}

func (q *streamQueue) ensureSpaceLocked() bool {
	if q.closed || q.count >= sendBufSize {
		return false
	}
	if len(q.ring) == 0 {
		q.ring = q.first[:]
		return true
	}
	if int(q.count) == len(q.ring) {
		newCap := len(q.ring) * 2
		if newCap > sendBufSize {
			newCap = sendBufSize
		}
		grown := make([]streamBatch, newCap)
		first := copy(grown, q.ring[q.head:])
		copy(grown[first:], q.ring[:q.head])
		q.first[0] = streamBatch{}
		q.ring = grown
		q.head = 0
		q.tail = q.count
	}
	return true
}

func (q *streamQueue) push(frames [][]byte, prepend []byte, owner Releaser) (ok, closed, wasEmpty bool) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false, true, false
	}
	if !q.ensureSpaceLocked() {
		q.mu.Unlock()
		return false, false, false
	}
	slot := &q.ring[q.tail]
	slot.slab = nil
	slot.slabFrames = nil
	slot.frames = slot.frames[:0]
	if prepend != nil {
		slot.frames = append(slot.frames, prepend)
	}
	slot.frames = append(slot.frames, frames...)
	slot.owner = owner
	q.tail = (q.tail + 1) & int32(len(q.ring)-1)
	wasEmpty = q.count == 0
	q.count++
	q.countAtomic.Store(q.count)
	q.mu.Unlock()
	return true, false, wasEmpty
}

// pushSlab enqueues a caller-owned slice of SlabFrames referencing slab without
// copying frames. Both slab and frames must remain immutable until owner.Release
// completes (or forever when owner is nil).
func (q *streamQueue) pushSlab(slab []byte, frames []SlabFrame, prepend []byte, owner Releaser) (ok, closed, wasEmpty bool) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false, true, false
	}
	if !q.ensureSpaceLocked() {
		q.mu.Unlock()
		return false, false, false
	}
	slot := &q.ring[q.tail]
	slot.slab = slab
	slot.slabFrames = frames
	// The pump swaps an empty descriptor list back into each consumed
	// slot. Unstamped slab sends never need the second half of the slot.
	if prepend != nil {
		slot.frames = append(slot.frames, prepend)
	}
	slot.owner = owner
	q.tail = (q.tail + 1) & int32(len(q.ring)-1)
	wasEmpty = q.count == 0
	q.count++
	q.countAtomic.Store(q.count)
	q.mu.Unlock()
	return true, false, wasEmpty
}

func (q *streamQueue) pushCopy(data []byte, prepend []byte) (ok, closed, wasEmpty bool) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false, true, false
	}
	if !q.ensureSpaceLocked() {
		q.mu.Unlock()
		return false, false, false
	}
	slot := &q.ring[q.tail]
	slot.slab = nil
	slot.slabFrames = nil
	slot.inline = append(slot.inline[:0], data...)
	slot.frames = slot.frames[:0]
	if prepend != nil {
		slot.frames = append(slot.frames, prepend)
	}
	slot.frames = append(slot.frames, slot.inline)
	slot.owner = nil
	q.tail = (q.tail + 1) & int32(len(q.ring)-1)
	wasEmpty = q.count == 0
	q.count++
	q.countAtomic.Store(q.count)
	q.mu.Unlock()
	return true, false, wasEmpty
}

func (q *streamQueue) popForPump(p *streamPumpScratch) (frames [][]byte, owner Releaser, ok bool) {
	if q.countAtomic.Load() == 0 {
		return nil, nil, false
	}
	q.mu.Lock()
	if q.count == 0 {
		q.mu.Unlock()
		return nil, nil, false
	}
	q.ring[q.head], p.batch = p.batch, q.ring[q.head]
	q.ring[q.head].owner = nil
	q.head = (q.head + 1) & int32(len(q.ring)-1)
	q.count--
	q.countAtomic.Store(q.count)
	owner = p.batch.owner
	p.batch.owner = nil
	q.mu.Unlock()

	if len(p.batch.slabFrames) > 0 {
		pf := p.frames[:0]
		if len(p.batch.frames) > 0 {
			pf = append(pf, p.batch.frames...)
		}
		slab := p.batch.slab
		for _, sf := range p.batch.slabFrames {
			pf = append(pf, slab[sf.Off:sf.Off+sf.Len])
		}
		p.frames = pf
		return pf, owner, true
	}
	return p.batch.frames, owner, true
}

func (q *streamQueue) finishPump(p *streamPumpScratch, owner Releaser) {
	if len(p.frames) > 0 {
		clear(p.frames)
		p.frames = p.frames[:0]
	}
	if len(p.batch.frames) > 0 {
		clear(p.batch.frames)
		p.batch.frames = p.batch.frames[:0]
	}
	p.batch.slab = nil
	p.batch.slabFrames = nil
	if owner != nil {
		owner.Release()
	}
}

func (q *streamQueue) closeAndDrain() {
	var owners []Releaser
	q.mu.Lock()
	q.closed = true
	if q.count > 0 && len(q.ring) > 0 {
		mask := int32(len(q.ring) - 1)
		for i := int32(0); i < q.count; i++ {
			idx := (q.head + i) & mask
			if q.ring[idx].owner != nil {
				owners = append(owners, q.ring[idx].owner)
				q.ring[idx].owner = nil
			}
			clear(q.ring[idx].frames)
			q.ring[idx].frames = q.ring[idx].frames[:0]
			q.ring[idx].slab = nil
			q.ring[idx].slabFrames = nil
		}
		q.head = 0
		q.tail = 0
		q.count = 0
		q.countAtomic.Store(0)
	}
	q.mu.Unlock()
	for _, owner := range owners {
		owner.Release()
	}
}

// popCopy pops one batch and returns a detached copy of its frames slice for
// white-box tests.
func (q *streamQueue) popCopy() ([][]byte, bool) {
	q.mu.Lock()
	if q.count == 0 {
		q.mu.Unlock()
		return nil, false
	}
	slot := &q.ring[q.head]
	total := len(slot.frames) + len(slot.slabFrames)
	out := make([][]byte, 0, total)
	for _, f := range slot.frames {
		out = append(out, append([]byte(nil), f...))
	}
	for _, sf := range slot.slabFrames {
		out = append(out, append([]byte(nil), slot.slab[sf.Off:sf.Off+sf.Len]...))
	}
	owner := slot.owner
	slot.owner = nil
	clear(slot.frames)
	slot.frames = slot.frames[:0]
	slot.slab = nil
	slot.slabFrames = nil
	q.head = (q.head + 1) & int32(len(q.ring)-1)
	q.count--
	q.countAtomic.Store(q.count)
	q.mu.Unlock()
	if owner != nil {
		owner.Release()
	}
	return out, true
}
