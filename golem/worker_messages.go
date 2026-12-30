package golem

import (
	"errors"
	"log"
	"sync"
	"sync/atomic"
)

var (
	// ErrWorkerUnavailable reports an invalid Worker endpoint.
	ErrWorkerUnavailable = errors.New("golem: Worker unavailable")
	// ErrWorkerCommandHandler reports that the destination has no handler.
	ErrWorkerCommandHandler = errors.New("golem: missing Worker command handler")
)

// Each Worker can admit at most this many requests. A transferred request
// keeps its original reservation until consumed, even if its new owner is full.
const (
	workerMessageCapacity = 4096
	workerServerReserve   = workerMessageCapacity / 4
	workerPlayerCapacity  = workerMessageCapacity - workerServerReserve
)

// WorkerMessagingStats counts internal commands and SendRequest deliveries.
// Accepted and Rejected belong to the sender, Forwarded to the departing
// Worker (once per message per transfer), Executed and Expired to the receiver.
// PendingReplies is a gauge. The other reply counters belong to the requester.
type WorkerMessagingStats struct {
	Accepted, Executed, Forwarded, Rejected, Expired uint64
	PendingReplies                                   int64
	Cancellations, Timeouts                          uint64
}

type workerMessageStats struct {
	accepted, executed, forwarded, rejected, expired atomic.Uint64
	pendingReplies                                   atomic.Int64
	cancellations, timeouts                          atomic.Uint64
}

// WorkerMessagingStats samples local messaging activity, or all Workers on a
// partitioned parent. It is safe to call concurrently with simulation.
func (s *Server) WorkerMessagingStats() WorkerMessagingStats {
	var stats WorkerMessagingStats
	add := func(w *Worker) {
		if m := w.messages.Load(); m != nil {
			stats.Accepted += m.stats.accepted.Load()
			stats.Executed += m.stats.executed.Load()
			stats.Forwarded += m.stats.forwarded.Load()
			stats.Rejected += m.stats.rejected.Load()
			stats.Expired += m.stats.expired.Load()
			stats.PendingReplies += m.stats.pendingReplies.Load()
			stats.Cancellations += m.stats.cancellations.Load()
			stats.Timeouts += m.stats.timeouts.Load()
		}
	}
	if s.worker != nil {
		add(s.worker)
	} else {
		for _, w := range s.gateway.workers {
			add(w)
		}
	}
	return stats
}

// Hooks only update engine bookkeeping. Gameplay completions must be
// scheduled separately on the appropriate simulation tick.
type workerMessageCompletion interface {
	active() bool
	complete(result any, err error)
}

type workerMessageKey struct {
	id       int64
	lifetime uint64 // zero only for Worker destinations
}

type workerMessage struct {
	key         workerMessageKey
	reservation *workerMessaging
	from        WorkerID
	command     any
	apply       func(*Worker, Entity) (any, error)
	completion  workerMessageCompletion
}

func (msg *workerMessage) playerInput() bool {
	_, ok := msg.completion.(playerCompletion)
	return ok
}

type workerMessaging struct {
	stats          workerMessageStats
	replies        atomic.Pointer[workerReplies]
	handlers       sync.Map // concrete Go payload type -> *workerCommandHandler
	reserved       atomic.Int64
	playerReserved atomic.Int64 // subset of reserved, charged until consumption even after a transfer
	ready          atomic.Bool
	mu             sync.Mutex
	pending        map[workerMessageKey][]*workerMessage
	order          []workerMessageKey
	count          int
	players        int              // subset of count, follows authority
	peak           int              // interval maximum, under mu
	full           uint64           // admissions refused for capacity during the interval
	batch          []*workerMessage // tick-owned
}

// CommandQueueStats measures the internal command inbox of one Worker.
// Pending excludes the batch already draining. It can exceed Capacity after
// a handoff, since moved commands keep their reservations on the prior Worker.
// Reserved counts outstanding slots charged here, wherever the commands run.
// Player input may reserve up to three quarters of Capacity. RejectedFull
// also counts refusals at this lower limit.
type CommandQueueStats struct {
	Capacity, Pending, PeakPending, Reserved int
	RejectedFull                             uint64
}

// TakeCommandQueueStats samples the inbox, then starts a new interval at the
// current depth. Use a single sampler per Worker. It is safe during dispatch
// and does not reset cumulative WorkerMessagingStats or allocate an inbox.
func (w *Worker) TakeCommandQueueStats() CommandQueueStats {
	stats := CommandQueueStats{Capacity: workerMessageCapacity}
	if m := w.messages.Load(); m != nil {
		m.mu.Lock()
		stats.Pending, stats.PeakPending = m.count, m.peak
		stats.Reserved, stats.RejectedFull = int(m.reserved.Load()), m.full
		m.peak, m.full = m.count, 0
		m.mu.Unlock()
	}
	return stats
}

func (w *Worker) messaging() *workerMessaging {
	if m := w.messages.Load(); m != nil {
		return m
	}
	m := new(workerMessaging)
	if w.messages.CompareAndSwap(nil, m) {
		return m
	}
	return w.messages.Load()
}

func (w *Worker) messageAuthority(id int64) authority {
	if w.partition != nil {
		return w.gateway.authority(id)
	}
	if lifetime, ok := w.reg.Incarnation(id); ok {
		return authority{worker: w, generation: lifetime, lifetime: lifetime}
	}
	return authority{}
}

// SendRequest queues immutable game data for the target's authoritative tick,
// including on an ordinary server (use srv.Worker()). Delivery follows the
// entity across transfers and expires on deletion. The caller must own or
// freeze referenced data and the handler must not capture mutable source state.
// Success means queue admission only. A full inbox returns ErrWorkerBusy.
func SendRequest[T any](from *Worker, id int64, value T, handle func(*Worker, Entity, T)) error {
	if from == nil || from.Server == nil || from.worker != from {
		return ErrWorkerUnavailable
	}
	if handle == nil {
		return from.rejectMessage(ErrWorkerCommandHandler)
	}
	a := from.messageAuthority(id)
	return from.queueEntityMessage(id, a.lifetime, func(w *Worker, e Entity) (any, error) {
		handle(w, e, value)
		return nil, nil
	}, nil)
}

func (w *Worker) rejectMessage(err error) error {
	w.messaging().stats.rejected.Add(1)
	return err
}

func (w *Worker) queueEntityMessage(id int64, lifetime uint64, apply func(*Worker, Entity) (any, error), completion workerMessageCompletion) error {
	if apply == nil {
		return w.rejectMessage(ErrWorkerCommandHandler)
	}
	return w.enqueueMessageForWorker(&workerMessage{
		key: workerMessageKey{id, lifetime}, apply: apply, completion: completion,
	}, nil)
}

// fixed is nil for entity routing. The old owner's inbox lock orders admission
// with takeMovedMessages. If publication won the race, retry the same lifetime.
func (w *Worker) enqueueMessageForWorker(msg *workerMessage, fixed *Worker) error {
	sender := w.messaging()
	for range 128 {
		dst := fixed
		var a authority
		if dst == nil {
			a = w.messageAuthority(msg.key.id)
			if a.worker == nil && a.transit == nil || a.lifetime != msg.key.lifetime {
				return w.rejectMessage(ErrAuthority)
			}
			dst = a.worker
			if a.transit != nil {
				dst = w.gateway.workers[a.transit.lane.source]
			}
		}
		m := dst.messaging()
		var err error
		if msg.command != nil {
			handler := dst
			if a.transit != nil {
				handler = a.transit.destination
			}
			_, err = handler.commandHandler(msg, nil)
		}
		m.mu.Lock()
		if a.revoked != nil && a.revoked.Load() && w.gateway.authority(msg.key.id).generation != a.generation {
			m.mu.Unlock()
			continue
		}
		if w.gateway.root.messagesStopped.Load() || dst.messagesStopped.Load() {
			m.mu.Unlock()
			return w.rejectMessage(ErrServerNotRunning)
		}
		if err != nil {
			m.mu.Unlock()
			return w.rejectMessage(err)
		}
		if m.fullLocked(msg.playerInput()) || a.transit != nil && len(a.transit.mail) >= workerMessageCapacity {
			m.full++
			m.mu.Unlock()
			return w.rejectMessage(ErrWorkerBusy)
		}
		m.reserved.Add(1)
		if msg.playerInput() {
			m.playerReserved.Add(1)
		}
		msg.reservation = m
		if a.transit != nil {
			a.transit.mail = append(a.transit.mail, msg)
		} else {
			m.appendLocked(msg)
		}
		sender.stats.accepted.Add(1)
		m.mu.Unlock()
		return nil
	}
	// Do not spin indefinitely if authority keeps changing during admission.
	return w.rejectMessage(ErrWorkerBusy)
}

func (m *workerMessaging) fullLocked(player bool) bool {
	if m.reserved.Load() >= workerMessageCapacity {
		return true
	}
	if player {
		return m.count >= workerMessageCapacity || m.players >= workerPlayerCapacity || m.playerReserved.Load() >= workerPlayerCapacity
	}
	// Imported player prefixes may already exceed the entire inbox. They
	// cannot consume this Worker's reserve for server-originated messages.
	return m.count >= workerMessageCapacity && m.count-m.players >= workerServerReserve
}

func (m *workerMessaging) appendLocked(msg *workerMessage) {
	if m.pending == nil {
		m.pending = make(map[workerMessageKey][]*workerMessage)
	}
	if _, ok := m.pending[msg.key]; !ok {
		m.order = append(m.order, msg.key)
	}
	m.pending[msg.key] = append(m.pending[msg.key], msg)
	m.count++
	if msg.playerInput() {
		m.players++
	}
	m.peak = max(m.peak, m.count)
	m.ready.Store(true)
}

// Most crossings have no work in flight for the moving members. Probe just
// their lifetimes before examining either queue's delivery order.
func containsMovingKey[V any](keys map[workerMessageKey]V, members []memberIdentity) bool {
	if len(keys) == 0 {
		return false
	}
	for _, m := range members {
		if _, ok := keys[workerMessageKey{m.id, m.lifetime}]; ok {
			return true
		}
	}
	return false
}

// Both simulation gates are held. No other operation takes two inbox locks.
// The directory already reflects the entire transfer, so this also picks up
// every moving group member. Arrival hooks may have enqueued newer commands
// on the destination already. Those must stay behind the transferred prefix.
func (w *Worker) takeMovedMessages(src *Worker, members []memberIdentity) {
	in := src.messages.Load()
	if in == nil || src == w {
		return
	}
	if q := in.replies.Load(); q != nil {
		w.takeMovedReplies(q, members)
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if !containsMovingKey(in.pending, members) {
		return
	}
	out := w.messaging()
	out.mu.Lock()
	defer out.mu.Unlock()
	keep := in.order[:0]
	for _, key := range in.order {
		if key.lifetime == 0 {
			keep = append(keep, key)
			continue
		}
		a := w.gateway.authority(key.id)
		if a.worker != w || a.lifetime != key.lifetime {
			keep = append(keep, key)
			continue
		}
		older := in.pending[key]
		delete(in.pending, key)
		if out.pending == nil {
			out.pending = make(map[workerMessageKey][]*workerMessage)
		}
		if _, ok := out.pending[key]; !ok {
			out.order = append(out.order, key)
		}
		out.pending[key] = append(older, out.pending[key]...)
		if in.players != 0 {
			for _, msg := range older {
				if msg.playerInput() {
					in.players--
					out.players++
				}
			}
		}
		in.count -= len(older)
		out.count += len(older)
		in.stats.forwarded.Add(uint64(len(older)))
	}
	in.order = keep
	out.peak = max(out.peak, out.count)
	in.ready.Store(in.count > 0)
	out.ready.Store(out.count > 0)
}

// Take a bounded snapshot before invoking any callback. New sends, even to a
// later target in this batch, wait for the next tick.
func (m *workerMessaging) take() {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := min(m.count, workerMessageCapacity)
	consumed := 0
	for _, key := range m.order {
		if n == 0 {
			break
		}
		q := m.pending[key]
		take := min(n, len(q))
		m.batch = append(m.batch, q[:take]...)
		n -= take
		if take < len(q) {
			clear(q[:take])
			m.pending[key] = q[take:]
			// A transferred backlog can span drains. Let other keys,
			// including predecessors of waiting player orders, make progress.
			m.order = append(m.order, key)
			consumed++
			break
		}
		delete(m.pending, key)
		consumed++
	}
	m.order = m.order[:copy(m.order, m.order[consumed:])]
	m.count -= len(m.batch)
	if m.players != 0 {
		m.sequencePlayers()
	}
	m.ready.Store(m.count > 0)
}

func (w *Worker) drainRequests() {
	m := w.messages.Load()
	if m == nil {
		return
	}
	if m.ready.Load() {
		w.dispatchRequests(m)
	}
	if q := m.replies.Load(); q != nil && q.poll.Load() {
		w.drainReplies(q)
	}
}

func (w *Worker) dispatchRequests(m *workerMessaging) {
	m.take()
	defer func() {
		clear(m.batch)
		m.batch = m.batch[:0]
	}()
	for _, msg := range m.batch {
		if c, ok := msg.completion.(playerCompletion); ok {
			// A predecessor in this snapshot may have failed. Keep the
			// reservation until its asynchronous error hook has run.
			if c.seq != 0 && c.route.doneSeq.Load()+1 != c.seq {
				m.mu.Lock()
				m.appendLocked(msg)
				m.mu.Unlock()
				continue
			}
			msg.reservation.playerReserved.Add(-1)
		}
		msg.reservation.reserved.Add(-1)
		var entity Entity
		var err error
		if key := msg.key; key.lifetime != 0 {
			a := w.messageAuthority(key.id)
			if a.worker == w && a.lifetime == key.lifetime {
				entity, _ = w.Get(key.id)
			}
			if entity == nil {
				err = ErrAuthority
			}
		}
		var handler *workerCommandHandler
		if err == nil && msg.command != nil {
			handler, err = w.commandHandler(msg, entity)
		}
		if msg.completion != nil && !msg.completion.active() {
			m.stats.expired.Add(1)
			continue
		}
		var result any
		if err == nil {
			m.stats.executed.Add(1)
			if handler != nil {
				result, err = handler.call(msg.from, entity, msg.command)
			} else {
				result, err = msg.apply(w, entity)
			}
		} else {
			m.stats.expired.Add(1)
			if msg.completion == nil && err != ErrAuthority {
				log.Printf("golem: Worker %d cannot deliver %T from %d: %v", w.id, msg.command, msg.from, err)
			}
		}
		if msg.completion != nil {
			msg.completion.complete(result, err)
		}
	}
}

func (s *Server) discardWorkerMessages() {
	if s.gateway == nil || s.gateway.root != s {
		return
	}
	for _, w := range s.gateway.workers {
		if m := w.messages.Load(); m != nil {
			m.mu.Lock()
			m.stats.expired.Add(uint64(m.count))
			m.pending, m.order, m.batch = nil, nil, nil
			m.count, m.players = 0, 0
			m.ready.Store(false)
			m.reserved.Store(0)
			m.playerReserved.Store(0)
			m.mu.Unlock()
			m.discardReplies()
		}
	}
}
