package golem

import (
	"math/bits"
	"sync"
)

// The normal case fits inline. Extra sites preserve the full WorkerID range.
type peerSet struct {
	near uint64
	far  map[WorkerID]bool
}

func (s *peerSet) has(id WorkerID) bool {
	if id < 64 {
		return s.near&(1<<id) != 0
	}
	return s.far[id]
}

func (s *peerSet) set(id WorkerID, on bool) {
	if id < 64 {
		if on {
			s.near |= 1 << id
		} else {
			s.near &^= 1 << id
		}
	} else if on {
		if s.far == nil {
			s.far = make(map[WorkerID]bool)
		}
		s.far[id] = true
	} else {
		delete(s.far, id)
	}
}

func (s *peerSet) empty() bool { return s.near == 0 && len(s.far) == 0 }

const replicaLimit = 4096
const replicaBatchSize = 64

// A batch contains at most 64 immutable messages. The return masks report
// refused and coalesced positions respectively. The transport must not keep
// the supplied slice after offerBatch returns.
type replicaTransport interface {
	offerBatch([]update) (uint64, uint64)
	drain() []update
	recycle([]update)
}

type replicaQueue struct {
	mu           sync.Mutex
	items, spare []update
	index        map[int64]int
}

func newReplicaQueue() *replicaQueue { return &replicaQueue{index: make(map[int64]int)} }

func (q *replicaQueue) offerBatch(batch []update) (rejected, merged uint64) {
	if len(batch) > replicaBatchSize {
		panic("golem: oversized replica batch")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, u := range batch {
		if at, ok := q.index[u.id]; ok {
			merged |= 1 << i
			old := &q.items[at]
			if old.generation < u.generation || old.generation == u.generation && old.seq <= u.seq {
				*old = u
			}
		} else if len(q.items) < replicaLimit {
			q.index[u.id] = len(q.items)
			q.items = append(q.items, u)
		} else {
			rejected |= 1 << i
		}
	}
	return rejected, merged
}

func (q *replicaQueue) drain() []update {
	q.mu.Lock()
	items := q.items
	q.items, q.spare = q.spare, nil
	clear(q.index)
	q.mu.Unlock()
	return items
}

func (q *replicaQueue) recycle(items []update) {
	clear(items)
	q.mu.Lock()
	q.spare = items[:0]
	q.mu.Unlock()
}

// Publication pointers stay entirely on the sending Worker. Only immutable
// updates enter the receiving queue.
type replicaOutbox struct {
	messages []update
	records  []*publication
}

func (w *Worker) queueReplica(peer *Worker, msg update, p *publication) {
	box := &w.outboxes[peer.id]
	if len(box.messages) == replicaBatchSize {
		w.flushReplicas(peer, box)
	}
	box.messages = append(box.messages, msg)
	box.records = append(box.records, p)
	p.pending++
}

func (w *Worker) flushReplicas(peer *Worker, box *replicaOutbox) {
	rejected, merged := peer.inbox.offerBatch(box.messages)
	for i, u := range box.messages {
		p := box.records[i]
		p.pending--
		if rejected&(1<<i) != 0 {
			p.retry.set(peer.id, true)
			continue
		}
		p.peers.set(peer.id, u.value != nil)
		if u.value != nil {
			w.replicaStats.Samples++
		}
		if u.value == nil && p.pending == 0 && p.retry.empty() && p.peers.empty() {
			delete(w.published, u.id)
		}
	}
	failed := bits.OnesCount64(rejected)
	w.counters.updates.Add(uint64(len(box.messages) - failed))
	if failed != 0 {
		w.replicaStats.Refused += uint64(failed)
		w.counters.retries.Add(uint64(failed))
	}
	if merged != 0 {
		w.replicaStats.Merged += uint64(bits.OnesCount64(merged))
		w.counters.coalesced.Add(uint64(bits.OnesCount64(merged)))
	}
	clear(box.messages)
	clear(box.records)
	box.messages = box.messages[:0]
	box.records = box.records[:0]
}

func (w *Worker) flushOutboxes() {
	for i := range w.outboxes {
		if box := &w.outboxes[i]; len(box.messages) > 0 {
			w.flushReplicas(w.gateway.workers[i], box)
		}
	}
}
