package net

import (
	"sync"
	"sync/atomic"
)

// Releaser is implemented by refcounted buffers handed to Session stream
// sends. Release is invoked once after the transport writes the batch or when
// the batch is discarded on session close/overflow.
type Releaser interface {
	Release()
}

type streamBatch struct {
	frames [][]byte
	inline []byte
	owner  Releaser
}

// streamQueue is a bounded FIFO ring buffer (cap sendBufSize) that recycles
// per-slot [][]byte headers and inline single-frame byte slices so steady-state
// replication and stream events allocate zero heap memory.
type streamQueue struct {
	mu          sync.Mutex
	ring        []streamBatch
	head        int
	tail        int
	count       int
	closed      bool
	atomicCount atomic.Int32
	pumpScratch streamBatch
}

func (q *streamQueue) len() int {
	return int(q.atomicCount.Load())
}

func (q *streamQueue) ensureSpaceLocked() bool {
	if q.closed || q.count >= sendBufSize {
		return false
	}
	if len(q.ring) == 0 {
		q.ring = make([]streamBatch, 8)
		return true
	}
	if q.count == len(q.ring) {
		newCap := len(q.ring) * 2
		if newCap > sendBufSize {
			newCap = sendBufSize
		}
		grown := make([]streamBatch, newCap)
		first := copy(grown, q.ring[q.head:])
		copy(grown[first:], q.ring[:q.head])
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
	slot.frames = slot.frames[:0]
	if prepend != nil {
		slot.frames = append(slot.frames, prepend)
	}
	slot.frames = append(slot.frames, frames...)
	slot.owner = owner
	q.tail = (q.tail + 1) & (len(q.ring) - 1)
	wasEmpty = q.count == 0
	q.count++
	q.atomicCount.Store(int32(q.count))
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
	slot.inline = append(slot.inline[:0], data...)
	slot.frames = slot.frames[:0]
	if prepend != nil {
		slot.frames = append(slot.frames, prepend)
	}
	slot.frames = append(slot.frames, slot.inline)
	slot.owner = nil
	q.tail = (q.tail + 1) & (len(q.ring) - 1)
	wasEmpty = q.count == 0
	q.count++
	q.atomicCount.Store(int32(q.count))
	q.mu.Unlock()
	return true, false, wasEmpty
}

func (q *streamQueue) popForPump() (frames [][]byte, owner Releaser, ok bool) {
	q.mu.Lock()
	if q.count == 0 {
		q.mu.Unlock()
		return nil, nil, false
	}
	q.ring[q.head], q.pumpScratch = q.pumpScratch, q.ring[q.head]
	q.ring[q.head].owner = nil
	q.head = (q.head + 1) & (len(q.ring) - 1)
	q.count--
	q.atomicCount.Store(int32(q.count))
	frames = q.pumpScratch.frames
	owner = q.pumpScratch.owner
	q.pumpScratch.owner = nil
	q.mu.Unlock()
	return frames, owner, true
}

func (q *streamQueue) finishPump(owner Releaser) {
	clear(q.pumpScratch.frames)
	q.pumpScratch.frames = q.pumpScratch.frames[:0]
	if owner != nil {
		owner.Release()
	}
}

func (q *streamQueue) closeAndDrain() {
	var owners []Releaser
	q.mu.Lock()
	q.closed = true
	if q.count > 0 && len(q.ring) > 0 {
		mask := len(q.ring) - 1
		for i := 0; i < q.count; i++ {
			idx := (q.head + i) & mask
			if q.ring[idx].owner != nil {
				owners = append(owners, q.ring[idx].owner)
				q.ring[idx].owner = nil
			}
			clear(q.ring[idx].frames)
			q.ring[idx].frames = q.ring[idx].frames[:0]
		}
		q.head = 0
		q.tail = 0
		q.count = 0
		q.atomicCount.Store(0)
	}
	q.mu.Unlock()
	for _, owner := range owners {
		owner.Release()
	}
}

// popCopy pops one batch and returns a detached copy of its frames slice (and
// copies any inline frame bytes) for white-box tests.
func (q *streamQueue) popCopy() ([][]byte, bool) {
	q.mu.Lock()
	if q.count == 0 {
		q.mu.Unlock()
		return nil, false
	}
	slot := &q.ring[q.head]
	out := make([][]byte, len(slot.frames))
	for i, f := range slot.frames {
		out[i] = append([]byte(nil), f...)
	}
	owner := slot.owner
	slot.owner = nil
	clear(slot.frames)
	slot.frames = slot.frames[:0]
	q.head = (q.head + 1) & (len(q.ring) - 1)
	q.count--
	q.atomicCount.Store(int32(q.count))
	q.mu.Unlock()
	if owner != nil {
		owner.Release()
	}
	return out, true
}
