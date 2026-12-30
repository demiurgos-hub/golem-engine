package golem

import (
	"errors"
	"sync"
	"sync/atomic"
)

// SessionMoveCallback runs on the destination tick before resuming input,
// or on the original tick owner on failure. A new OnConnect is never fired.
type SessionMoveCallback func(*Worker, *Session, error)

type sessionMove struct {
	source, destination *Worker
	route               *sessionRoute
	epoch               uint64
	target              workerMessageKey
	done                SessionMoveCallback
	retry               transferRetry // only the current destination, under its gate
}

type sessionMoves struct {
	active  atomic.Bool
	mu      sync.Mutex
	pending map[*sessionMove]struct{}
}

// MoveSession requests relocation of an unbound session from its current
// Worker tick. An admission error schedules no callback. A successful admission
// holds further input until done returns. Shutdown discards outstanding moves.
// On contention the destination first retries without blocking and may
// shift its next deadline by up to one eighth of a period. After two busy
// ticks it can wait for a progressing source for up to two tick periods
// (capped at 100 ms). Sustained contention can cause repeated overruns
// and reduce tick frequency. The simulation step stays fixed.
func (w *Worker) MoveSession(sessionID int64, to WorkerID, done SessionMoveCallback) error {
	if w.partition == nil || to < 0 || int(to) >= len(w.gateway.workers) {
		return ErrWorkerUnavailable
	}
	return w.moveUnbound(sessionID, w.gateway.workers[to], workerMessageKey{}, done)
}

// MoveSessionToEntity routes a reconnect to the current authority for a
// published lifetime. It follows handoffs and rejects deletion or ID reuse.
// Waiting and callback timing follow MoveSession.
func (w *Worker) MoveSessionToEntity(sessionID, entityID int64, done SessionMoveCallback) error {
	if w.partition == nil {
		return ErrWorkerUnavailable
	}
	a := w.gateway.authority(entityID)
	if a.worker == nil {
		return ErrAuthority
	}
	return w.moveUnbound(sessionID, nil, workerMessageKey{entityID, a.lifetime}, done)
}

func (w *Worker) moveUnbound(sid int64, dst *Worker, key workerMessageKey, done SessionMoveCallback) error {
	if done == nil {
		return errors.New("golem: missing session move callback")
	}
	if w.gateway.root.messagesStopped.Load() {
		return ErrServerNotRunning
	}
	r := w.localSessions[sid]
	if r == nil {
		return ErrWorkerUnavailable
	}
	if r.move != nil || w.transferring {
		return ErrWorkerBusy
	}
	if !w.activeLocalSession(sid) {
		return ErrWorkerUnavailable
	}
	w.avatarMu.Lock()
	bound := w.sessionAvatar[sid] != 0
	w.avatarMu.Unlock()
	if bound {
		return errors.New("golem: cannot move a session with an avatar")
	}
	q := &w.gateway.moves
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) >= 4096 {
		return ErrWorkerBusy
	}
	if q.pending == nil {
		q.pending = make(map[*sessionMove]struct{})
	}
	r.move = &sessionMove{source: w, destination: dst, route: r, epoch: r.epoch, target: key, done: done}
	q.pending[r.move] = struct{}{}
	q.active.Store(true)
	return nil
}

// The routing fields are immutable. A source may cancel a closed session even if
// its intended destination has stalled. Never hold the list lock over a
// simulation lock or callback.
func (m *sessionMove) destinationNow() *Worker {
	if m.destination != nil {
		return m.destination
	}
	a := m.source.gateway.authority(m.target.id)
	if a.lifetime != m.target.lifetime {
		return nil
	}
	return a.worker
}

func (w *Worker) drainSessionMoves() {
	q := &w.gateway.moves
	if !q.active.Load() {
		return
	}
	q.mu.Lock()
	var batch []*sessionMove
	for m := range q.pending {
		if m.source == w || m.destinationNow() == w {
			batch = append(batch, m)
		}
	}
	q.mu.Unlock()
	for _, m := range batch {
		src, r := m.source, m.route
		if src != w && !src.gate.TryLock() {
			if m.destinationNow() != w || r.closing() {
				continue
			}
			if !w.waitForTransfer(src, &m.retry, tickSession) {
				if m.destinationNow() == w && !r.closing() {
					w.missedSlot(src)
				}
				continue
			}
		}
		completed, err := w.trySessionMove(m)
		if src != w {
			src.gate.Unlock()
		}
		if !completed {
			continue
		}
		q.mu.Lock()
		delete(q.pending, m)
		q.active.Store(len(q.pending) != 0)
		q.mu.Unlock()
		m.done(w, r.session, err)
		r.mu.Lock()
		r.notifyLocked()
		r.mu.Unlock()
	}
}

func (r *sessionRoute) closing() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed || r.session.IsClosing()
}

func (w *Worker) trySessionMove(m *sessionMove) (bool, error) {
	src, r := m.source, m.route
	if src.localSessions[r.session.ID] != r || r.move != m || r.epoch != m.epoch {
		return false, nil
	}
	dst := m.destinationNow()
	if closed := r.closing(); closed || dst == nil {
		if src != w {
			return false, nil
		}
		r.move = nil
		if closed {
			return true, ErrWorkerUnavailable
		}
		return true, ErrAuthority
	}
	if dst != w {
		return false, nil
	}
	if m.target.id != 0 {
		if _, ok := w.reg.PublishedSpace(m.target.id); !ok {
			return false, nil
		}
	}
	r.move = nil
	if src != w {
		w.transferSession(src, r.session.ID)
	}
	return true, nil
}
