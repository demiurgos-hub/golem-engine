package golem

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// ErrWorkerSourceStale reports that a request's source lifetime has ended.
var ErrWorkerSourceStale = fmt.Errorf("golem: stale Worker request source: %w", ErrAuthority)

const (
	workerReplyCapacity = 4096
	workerReplyTimeout  = 5 * time.Second
)

// RequestWorkerCommand queues an owned command and delivers its typed reply on
// the originating Worker's tick. An admission error never triggers done. Without
// an explicit deadline the request expires after five seconds. Cancellation
// can suppress pending work but cannot undo gameplay. Shutdown discards callbacks.
func RequestWorkerCommand[R any](ctx context.Context, from *Worker, target WorkerCommandTarget, command any, done func(R, error)) error {
	var callback func(*Worker, Entity, R, error)
	if done != nil {
		callback = func(_ *Worker, _ Entity, result R, err error) { done(result, err) }
	}
	return requestWorkerCommand(ctx, from, nil, target, command, callback)
}

// RequestWorkerCommandFrom follows a locally authoritative source across
// handoffs. Use the Worker and entity supplied to done. Capturing mutable
// state from the submitting Worker is unsafe. If the source lifetime ends,
// done runs on the original Worker with nil source and ErrWorkerSourceStale.
// Admission, deadlines and cancellation work as in RequestWorkerCommand.
func RequestWorkerCommandFrom[R any](ctx context.Context, from *Worker, sourceID int64, target WorkerCommandTarget, command any, done func(*Worker, Entity, R, error)) error {
	return requestWorkerCommand(ctx, from, &sourceID, target, command, done)
}

// Only this correlation ID goes into the command inbox. An expired request
// releases its context, callback and result even if the target has stopped
// ticking or is still inside a handler.
type workerReplyID struct {
	origin *Worker
	seq    uint64
}

type workerReply struct {
	id        workerReplyID
	source    workerMessageKey
	done      func(*Worker, Entity, any, error)
	ctx       context.Context // nil once a result or cancellation has won
	deadline  time.Time
	completed time.Time
	result    any
	err       error
}

type workerReplies struct {
	mu           sync.Mutex
	next         uint64
	pending      map[uint64]*workerReply  // owned by the sender until callback or shutdown
	sources      map[workerMessageKey]int // live source lifetimes polled here
	poll         atomic.Bool
	local, spare []*workerReply // tick responsibility follows source authority
}

// Stale-source completions sent back to the original Worker no longer
// migrate, but may still carry an old source ID.
func (q *workerReplies) trackSource(key workerMessageKey) {
	if key.lifetime == 0 {
		return
	}
	if q.sources == nil {
		q.sources = make(map[workerMessageKey]int)
	}
	q.sources[key]++
}

func (q *workerReplies) releaseSource(key workerMessageKey) {
	if q.sources[key] > 1 {
		q.sources[key]--
	} else {
		delete(q.sources, key)
	}
}

func (m *workerMessaging) replyQueue() *workerReplies {
	if q := m.replies.Load(); q != nil {
		return q
	}
	q := new(workerReplies)
	if m.replies.CompareAndSwap(nil, q) {
		return q
	}
	return m.replies.Load()
}

func requestWorkerCommand[R any](ctx context.Context, from *Worker, sourceID *int64, target WorkerCommandTarget, command any, done func(*Worker, Entity, R, error)) error {
	if from == nil || from.Server == nil || from.worker != from {
		return ErrWorkerUnavailable
	}
	if done == nil {
		return from.rejectMessage(fmt.Errorf("%w: nil reply callback", ErrWorkerCommandHandler))
	}
	if ctx == nil {
		return from.rejectMessage(errors.New("golem: Worker request requires non-nil context"))
	}
	if err := ctx.Err(); err != nil {
		return from.rejectMessage(err)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(workerReplyTimeout)
	} else if !time.Now().Before(deadline) {
		return from.rejectMessage(context.DeadlineExceeded)
	}

	m := from.messaging()
	q := m.replyQueue()
	q.mu.Lock()
	defer q.mu.Unlock()
	if from.gateway.root.messagesStopped.Load() || from.messagesStopped.Load() {
		return from.rejectMessage(ErrServerNotRunning)
	}
	var source workerMessageKey
	if sourceID != nil {
		a := from.messageAuthority(*sourceID)
		if _, published := from.reg.PublishedSpace(*sourceID); a.worker != from || !published {
			return from.rejectMessage(ErrAuthority)
		}
		source = workerMessageKey{*sourceID, a.lifetime}
	}
	if len(q.pending) >= workerReplyCapacity {
		return from.rejectMessage(ErrWorkerBusy)
	}
	if q.pending == nil {
		q.pending = make(map[uint64]*workerReply)
	}
	q.next++
	r := &workerReply{id: workerReplyID{from, q.next}, source: source, ctx: ctx, deadline: deadline}
	r.done = func(w *Worker, source Entity, result any, err error) {
		value, ok := result.(R)
		if !ok && err == nil {
			err = fmt.Errorf("%w: unexpected reply %T for %T", ErrWorkerCommandType, result, value)
		}
		done(w, source, value, err)
	}
	// Reserve before making the command visible. The same lock orders source
	// validation with handoff and prevents a result racing admission rollback.
	q.pending[q.next] = r
	if err := sendWorkerCommand(from, target, command, r.id); err != nil {
		delete(q.pending, q.next)
		return err
	}
	m.stats.pendingReplies.Add(1)
	if from.partition != nil {
		q.trackSource(source)
	}
	q.local = append(q.local, r)
	q.poll.Store(true)
	return nil
}

// All terminal transitions serialize on the origin's reply lock. Check the
// clock both before gameplay and when it returns, even if no sender tick ran.
func (r *workerReply) waiting(now time.Time) bool {
	if r.ctx == nil {
		return false
	}
	err := r.ctx.Err()
	if err == nil {
		if now.Before(r.deadline) {
			return true
		}
		err = context.DeadlineExceeded
	}
	stats := &r.id.origin.messaging().stats
	if err == context.DeadlineExceeded {
		stats.timeouts.Add(1)
	} else {
		stats.cancellations.Add(1)
	}
	r.ctx, r.err, r.completed = nil, err, now
	return false
}

func (id workerReplyID) active() bool {
	q := id.origin.messaging().replies.Load()
	q.mu.Lock()
	defer q.mu.Unlock()
	r := q.pending[id.seq]
	return r != nil && !id.origin.gateway.root.messagesStopped.Load() && r.waiting(time.Now())
}

func (id workerReplyID) complete(result any, err error) {
	q := id.origin.messaging().replies.Load()
	q.mu.Lock()
	defer q.mu.Unlock()
	if id.origin.gateway.root.messagesStopped.Load() {
		return // Finalization cancels requests still in flight at shutdown.
	}
	now := time.Now()
	if r := q.pending[id.seq]; r != nil && r.waiting(now) {
		r.ctx, r.result, r.err, r.completed = nil, result, err, now
	}
}

// Both execution gates are held after authority publication. Move the
// polling responsibility even for requests still waiting on another Worker.
// Like command prefixes these retain their original reservation.
func (w *Worker) takeMovedReplies(in *workerReplies, members []memberIdentity) {
	w.importReplies(w.detachReplies(in, members, nil))
}
func (w *Worker) detachReplies(in *workerReplies, members []memberIdentity, m *migration) []*workerReply {
	// Even a currently empty queue can have its first admission underway.
	// The lock pairs with the sender's authority check before publication.
	in.mu.Lock()
	if !containsMovingKey(in.sources, members) {
		in.mu.Unlock()
		return nil
	}
	keep := in.local[:0]
	var moved []*workerReply
	for _, r := range in.local {
		if r.source.lifetime != 0 {
			a := w.messageAuthority(r.source.id)
			if (m == nil && a.worker == w || m != nil && a.transit == m) && a.lifetime == r.source.lifetime {
				in.releaseSource(r.source)
				moved = append(moved, r)
				continue
			}
		}
		keep = append(keep, r)
	}
	clear(in.local[len(keep):])
	in.local = keep
	in.poll.Store(len(keep) > 0)
	in.mu.Unlock()
	return moved
}
func (w *Worker) importReplies(moved []*workerReply) {
	if len(moved) != 0 {
		out := w.messaging().replyQueue()
		out.mu.Lock()
		for _, r := range moved {
			out.trackSource(r.source)
		}
		out.local = append(moved, out.local...)
		out.poll.Store(true)
		out.mu.Unlock()
	}
}

func (w *Worker) drainReplies(q *workerReplies) {
	q.mu.Lock()
	batch := q.local
	q.local, q.spare = q.spare, nil
	q.mu.Unlock()

	// A fixed cutoff prevents a later result racing past an earlier one
	// while we walk the batch. Callbacks run with no inbox locks held.
	now := time.Now()
	keep := batch[:0]
	budget := workerReplyCapacity
	for _, r := range batch {
		if budget == 0 || w.gateway.root.messagesStopped.Load() || !w.deliverReply(r, now) {
			keep = append(keep, r)
		} else {
			if w.partition != nil && r.source.lifetime != 0 {
				q.mu.Lock()
				q.releaseSource(r.source)
				q.mu.Unlock()
			}
			budget--
		}
	}
	clear(batch[len(keep):])
	q.mu.Lock()
	queued := q.local
	q.local = append(keep, queued...)
	clear(queued)
	q.spare = queued[:0]
	q.poll.Store(len(q.local) > 0)
	q.mu.Unlock()
}

func (w *Worker) deliverReply(r *workerReply, now time.Time) bool {
	var entity Entity
	if key := r.source; key.lifetime != 0 {
		a := w.messageAuthority(key.id)
		if a.worker == w && a.lifetime == key.lifetime {
			entity, _ = w.Get(key.id)
		}
	}
	m := r.id.origin.messaging()
	q := m.replies.Load()
	q.mu.Lock()
	if r.source.lifetime != 0 && entity == nil {
		r.ctx, r.result, r.err = nil, nil, ErrWorkerSourceStale
		if w != r.id.origin {
			q.local = append(q.local, r)
			q.poll.Store(true)
			q.mu.Unlock()
			return true
		}
	} else if r.waiting(now) || r.completed.After(now) {
		q.mu.Unlock()
		return false
	}
	delete(q.pending, r.id.seq)
	m.stats.pendingReplies.Add(-1)
	q.mu.Unlock()
	r.done(w, entity, r.result, r.err)
	return true
}

func (m *workerMessaging) discardReplies() {
	q := m.replies.Load()
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range q.pending {
		if r.ctx != nil {
			m.stats.cancellations.Add(1)
		}
	}
	m.stats.pendingReplies.Store(0)
	q.pending, q.sources, q.local, q.spare = nil, nil, nil, nil
	q.poll.Store(false)
}
