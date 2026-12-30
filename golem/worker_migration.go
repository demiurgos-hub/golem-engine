package golem

import (
	"slices"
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
	policy, recallTick           uint64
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
	callbacks                    time.Duration
	recalled                     bool
	login                        *sessionMove
}

func (m *migration) status() migrationState { return migrationState(m.state.Load()) }
func (m *migration) resolve(err error) {
	m.failure, m.finished = err, time.Now()
	// A completed landing no longer consumes a suspension slot, even
	// when the source has not yet reached its settlement phase.
	if m.destination != nil && m.status() == claimed {
		m.destination.arrivals.detached.Add(-1)
	}
	if err != nil {
		m.state.Store(uint32(returning))
	} else {
		m.state.Store(uint32(landed))
	}
}

// Only ready lanes participate in the round robin. The mutex protects queue
// metadata, never a simulation step, service operation or callback.
type migrationQueue struct {
	mu                   sync.Mutex
	lanes                map[migrationLane][]*migration
	ready                []migrationLane
	waiting              []*migration
	reserved             atomic.Int32
	logins, intervalPeak atomic.Int32
	intervalRefused      atomic.Uint64
	detached             atomic.Int32
	peak                 atomic.Int32
	refused              atomic.Uint64
	current              atomic.Uint64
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
		q.refuse()
		return false
	}
	q.observeDepth()
	return true
}
func (q *migrationQueue) refuse() { q.refused.Add(1); q.intervalRefused.Add(1) }
func (q *migrationQueue) observeDepth() {
	n := q.reserved.Load() + q.logins.Load()
	for _, v := range []*atomic.Int32{&q.peak, &q.intervalPeak} {
		for peak := v.Load(); n > peak; peak = v.Load() {
			if v.CompareAndSwap(peak, n) {
				break
			}
		}
	}
}
func (m *migration) loginDestination(dst *Worker) {
	if m.destination == dst {
		return
	}
	if m.destination != nil {
		m.destination.arrivals.withdraw(m)
		m.destination.arrivals.logins.Add(-1)
	}
	m.destination = dst
	if dst != nil {
		dst.arrivals.logins.Add(1)
		dst.arrivals.observeDepth()
	}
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
	if m.destination != nil {
		q.detached.Add(-1)
		m.recallTick = m.destination.progress.tick.Load()
	}
	m.recalled = true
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
	q.reserved.Add(-1)
	m.state.Store(uint32(settled))
}

func (w *Worker) newMigration(dst *Worker, kind migrationKind) *migration {
	return &migration{id: w.gateway.version.Add(1), lane: migrationLane{w.id, kind}, destination: dst, started: time.Now()}
}

const migrationStallTimeout = 10 * time.Second

func (w *Worker) migrationStalled() bool {
	if last := w.LastTickCompleted(); !last.IsZero() {
		return time.Since(last) >= migrationStallTimeout
	}
	started := w.progress.started.Load()
	return started != 0 && time.Since(healthOrigin)-time.Duration(started) >= migrationStallTimeout
}

func (m *migration) stalled() bool {
	if time.Since(m.suspended) < migrationStallTimeout {
		return false
	}
	last := m.destination.LastTickCompleted()
	return last.IsZero() || time.Since(last) >= migrationStallTimeout
}

// Under contention each eligible lane can claim one of the next free
// slots. A successful head leaves the rotation, so a busy lane can use
// surplus capacity but cannot take the last slot from an older waiter.
func (q *migrationQueue) takeSlot(m *migration) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	free := maxDetached - int(q.detached.Load())
	for i, head := range q.waiting {
		if head.lane != m.lane {
			continue
		}
		if head != m || i >= free {
			return false
		}
		q.waiting = slices.Delete(q.waiting, i, i+1)
		q.detached.Add(1)
		return true
	}
	if free <= len(q.waiting) {
		q.waiting = append(q.waiting, m)
		return false
	}
	q.detached.Add(1)
	return true
}

func (q *migrationQueue) withdraw(m *migration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if i := slices.Index(q.waiting, m); i >= 0 {
		q.waiting = slices.Delete(q.waiting, i, i+1)
	}
}
