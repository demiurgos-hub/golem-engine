package net

import (
	"sync"
	"sync/atomic"
	"time"
)

type eventualDatagramItem struct {
	batchTick               uint32
	timed, legacyProjection bool
	token                   uint64
	queuedAt                time.Time
	payload                 []byte
	slab                    []byte
	slabFrames              []SlabFrame
	owner                   Releaser
}

// eventualQueue is a bounded FIFO ring buffer (cap sendBufSize) for outbound
// eventual-state datagrams. Like streamQueue, it stores the common single
// pending datagram inline and releases every slab owner exactly once on encode,
// rejection, overflow, or session close.
type eventualQueue struct {
	mu          sync.Mutex
	ring        []eventualDatagramItem
	head        int32
	tail        int32
	count       int32
	countAtomic atomic.Int32
	closed      bool
	first       [1]eventualDatagramItem
}

func (q *eventualQueue) len() int {
	return int(q.countAtomic.Load())
}

func (q *eventualQueue) markClosed() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
}

func (q *eventualQueue) ensureSpaceLocked() bool {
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
		grown := make([]eventualDatagramItem, newCap)
		first := copy(grown, q.ring[q.head:])
		copy(grown[first:], q.ring[:q.head])
		q.first[0] = eventualDatagramItem{}
		q.ring = grown
		q.head = 0
		q.tail = q.count
	}
	return true
}

func (q *eventualQueue) pushOwned(token uint64, payload []byte, now time.Time) (ok, closed, wasEmpty bool) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false, true, false
	}
	if !q.ensureSpaceLocked() {
		q.mu.Unlock()
		return false, false, false
	}
	q.ring[q.tail] = eventualDatagramItem{
		token:    token,
		queuedAt: now,
		payload:  payload,
	}
	q.tail = (q.tail + 1) & int32(len(q.ring)-1)
	wasEmpty = q.count == 0
	q.count++
	q.countAtomic.Store(q.count)
	q.mu.Unlock()
	return true, false, wasEmpty
}

func (q *eventualQueue) pushSlab(token uint64, slab []byte, frames []SlabFrame, owner Releaser, now time.Time, batch uint64, timed bool) (ok, closed, wasEmpty bool) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false, true, false
	}
	if !q.ensureSpaceLocked() {
		q.mu.Unlock()
		return false, false, false
	}
	q.ring[q.tail] = eventualDatagramItem{
		token:      token,
		queuedAt:   now,
		slab:       slab,
		slabFrames: frames,
		batchTick:  uint32(batch), timed: batch != 0 && timed, legacyProjection: batch != 0 && !timed,
		owner: owner,
	}
	q.tail = (q.tail + 1) & int32(len(q.ring)-1)
	wasEmpty = q.count == 0
	q.count++
	q.countAtomic.Store(q.count)
	q.mu.Unlock()
	return true, false, wasEmpty
}

func (q *eventualQueue) pop() (eventualDatagramItem, bool) {
	if q.countAtomic.Load() == 0 {
		return eventualDatagramItem{}, false
	}
	q.mu.Lock()
	if q.count == 0 {
		q.mu.Unlock()
		return eventualDatagramItem{}, false
	}
	item := q.ring[q.head]
	q.ring[q.head] = eventualDatagramItem{}
	q.head = (q.head + 1) & int32(len(q.ring)-1)
	q.count--
	q.countAtomic.Store(q.count)
	q.mu.Unlock()
	return item, true
}

func (q *eventualQueue) closeAndDrain() {
	var owners []Releaser
	q.mu.Lock()
	q.closed = true
	if q.count > 0 && len(q.ring) > 0 {
		mask := int32(len(q.ring) - 1)
		for i := int32(0); i < q.count; i++ {
			idx := (q.head + i) & mask
			if q.ring[idx].owner != nil {
				owners = append(owners, q.ring[idx].owner)
			}
			q.ring[idx] = eventualDatagramItem{}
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
