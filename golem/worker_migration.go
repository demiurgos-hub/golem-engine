package golem

import (
	"sync"
	"sync/atomic"
	"time"
)

type migrationState uint32

const (
	queued migrationState = iota
	offered
	claimed
	landed
	returning
	settled
)

type migrationKind uint8

const (
	crossingMove migrationKind = iota
	teleportMove
	loginMove
)
const (
	maxTransfers      = 1024
	maxSessionsMoving = 4096
	maxDetached       = 128
)

type migrationLane struct {
	source WorkerID
	kind   migrationKind
}

// The state publishes ownership of the payload. Only the source can change
// queued and only the claimant can finish a claimed transfer. A reserved
// source entry doubles as the settlement slot, even if its queue is full.
type migration struct {
	entity                       *handoff
	mail                         []*workerMessage // synchronized by the original inbox
	replies                      []*workerReply
	deletes                      []memberIdentity
	data                         *transferPayload
	id                           uint64
	lane                         migrationLane
	destination                  *Worker
	state                        atomic.Uint32
	started, suspended, finished time.Time
	failure                      error
	login                        *sessionMove
}

func (m *migration) status() migrationState { return migrationState(m.state.Load()) }
func (m *migration) resolve(err error) {
	m.failure, m.finished = err, time.Now()
	if err != nil {
		m.state.Store(uint32(returning))
	} else {
		m.state.Store(uint32(landed))
	}
}

// Only ready lanes participate in the round robin. The mutex protects queue
// metadata, never a simulation step, service operation or callback.
type migrationQueue struct {
	mu       sync.Mutex
	lanes    map[migrationLane][]*migration
	ready    []migrationLane
	reserved atomic.Int32
	detached atomic.Int32
	peak     atomic.Int32
	refused  atomic.Uint64
	current  atomic.Uint64
}

func reserveCount(count *atomic.Int32, limit int32) bool {
	for {
		n := count.Load()
		if n >= limit {
			return false
		}
		if count.CompareAndSwap(n, n+1) {
			return true
		}
	}
}
func (q *migrationQueue) reserve() bool {
	if !reserveCount(&q.reserved, maxTransfers) {
		q.refused.Add(1)
		return false
	}
	for n, peak := q.reserved.Load(), q.peak.Load(); n > peak; peak = q.peak.Load() {
		if q.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	return true
}

func (q *migrationQueue) publish(m *migration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lanes == nil {
		q.lanes = make(map[migrationLane][]*migration)
	}
	if len(q.lanes[m.lane]) == 0 {
		q.ready = append(q.ready, m.lane)
	}
	m.suspended = time.Now()
	m.state.Store(uint32(offered))
	q.lanes[m.lane] = append(q.lanes[m.lane], m)
}

func (q *migrationQueue) claim() *migration {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.ready) == 0 {
		return nil
	}
	lane := q.ready[0]
	group := q.lanes[lane]
	m := group[0]
	if !m.state.CompareAndSwap(uint32(offered), uint32(claimed)) {
		panic("invalid migration claim")
	}
	group[0] = nil
	copy(q.ready, q.ready[1:])
	if len(group) == 1 {
		delete(q.lanes, lane)
		q.ready = q.ready[:len(q.ready)-1]
	} else {
		q.lanes[lane] = group[1:]
		q.ready[len(q.ready)-1] = lane
	}
	return m
}

func (q *migrationQueue) recall(m *migration, err error) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !m.state.CompareAndSwap(uint32(offered), uint32(returning)) {
		return false
	}
	m.failure, m.finished = err, time.Now()
	lane := m.lane
	group := q.lanes[lane]
	for i, item := range group {
		if item != m {
			continue
		}
		copy(group[i:], group[i+1:])
		group[len(group)-1] = nil
		if len(group) > 1 {
			q.lanes[lane] = group[:len(group)-1]
		} else {
			delete(q.lanes, lane)
			for j, l := range q.ready {
				if l == lane {
					q.ready = append(q.ready[:j], q.ready[j+1:]...)
					break
				}
			}
		}
		return true
	}
	panic("missing offered migration")
}

func (q *migrationQueue) release(m *migration) {
	if !m.suspended.IsZero() {
		q.detached.Add(-1)
	}
	q.reserved.Add(-1)
	m.state.Store(uint32(settled))
}

func (w *Worker) newMigration(dst *Worker, kind migrationKind) *migration {
	return &migration{id: w.gateway.version.Add(1), lane: migrationLane{w.id, kind}, destination: dst, started: time.Now()}
}

func (m *migration) stalled() bool {
	if time.Since(m.suspended) < 10*time.Second {
		return false
	}
	last := m.destination.LastTickCompleted()
	return last.IsZero() || time.Since(last) > 10*time.Second
}
