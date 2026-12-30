package golem

import (
	"errors"
	"time"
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
	view                *sessionView
}

// MoveSession requests relocation of an unbound session from its current
// Worker tick. An admission error schedules no callback. A successful admission
// holds further input until done returns. Shutdown discards outstanding moves.
// Ready moves, including same-Worker moves, share a soft quarter-tick
// arrival budget. Games should queue players before admitting login bursts.
func (w *Worker) MoveSession(sessionID int64, to WorkerID, done SessionMoveCallback) error {
	if w.partition == nil || to < 0 || int(to) >= len(w.gateway.workers) {
		return ErrWorkerUnavailable
	}
	return w.moveUnbound(sessionID, w.gateway.workers[to], workerMessageKey{}, done)
}

// MoveSessionToEntity routes a reconnect to the current authority for a
// published lifetime. It follows handoffs and rejects deletion or ID reuse.
// Once detached, the session keeps its view and input through retargeting.
// Waiting and callback timing follow MoveSession.
func (w *Worker) MoveSessionToEntity(sessionID, entityID int64, done SessionMoveCallback) error {
	if w.partition == nil {
		return ErrWorkerUnavailable
	}
	a := w.gateway.authority(entityID)
	if !a.exists() {
		return ErrAuthority
	}
	return w.moveUnbound(sessionID, a.worker, workerMessageKey{entityID, a.lifetime}, done)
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
	if !reserveCount(&w.gateway.moving, maxSessionsMoving) {
		if dst != nil {
			dst.arrivals.refuse()
		}
		return ErrWorkerBusy
	}
	r.move = &sessionMove{source: w, destination: dst, route: r, epoch: r.epoch, target: key, done: done}
	m := w.newMigration(nil, loginMove)
	m.loginDestination(dst)
	m.login = r.move
	w.relocations = append(w.relocations, m)
	return nil
}

func (r *sessionRoute) closing() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed || r.session.IsClosing()
}

func (s *sessionMove) targetWorker() (*Worker, error) {
	if s.route.closing() {
		return nil, ErrWorkerUnavailable
	}
	if s.target.id == 0 {
		return s.destination, nil
	}
	a := s.source.gateway.authority(s.target.id)
	if a.lifetime != s.target.lifetime {
		return nil, ErrAuthority
	}
	return a.worker, nil
}

// The moving marker pauses even an already decoded input batch. Only
// detach after its handler has saved the unconsumed suffix.
func (w *Worker) publishSessions() {
	for _, m := range w.relocations {
		if m.status() != queued {
			continue
		}
		dst, err := m.login.targetWorker()
		if err != nil {
			dst = nil
		}
		w.offerSession(m, dst)
	}
}

func (w *Worker) offerSession(m *migration, dst *Worker) {
	m.loginDestination(dst)
	if dst == nil || !dst.arrivals.takeSlot(m) {
		return
	}
	s := m.login
	if dst != w && s.view == nil {
		s.view = w.detachSession(s.route.session.ID)
	}
	dst.arrivals.publish(m)
}

func (w *Worker) settleSessions(shutdown bool) {
	batch := w.relocations
	if len(batch) == 0 {
		return
	}
	w.relocations = nil
	keep := batch[:0]
	for _, m := range batch {
		s := m.login
		state := m.status()
		if state == offered {
			target, reason := s.targetWorker()
			if shutdown || m.stalled() {
				reason = ErrWorkerUnavailable
			}
			if reason == nil && target != m.destination {
				reason = errFollowSession
			}
			if reason != nil {
				m.destination.arrivals.recall(m, reason)
				state = m.status()
			}
		}
		var err error
		switch state {
		case queued:
			dst, e := s.targetWorker()
			if !shutdown && e == nil {
				if dst == w {
					w.offerSession(m, dst)
				} else {
					m.loginDestination(dst)
				}
				keep = append(keep, m)
				continue
			}
			err = e
		case returning:
			err = m.failure
			if !shutdown && errors.Is(err, errFollowSession) {
				// Keep the original route detached and retain its view. Even a single
				// replication pass on the source could consume pending exit revisions.
				m.loginDestination(nil)
				m.failure, m.recalled, m.recallTick = nil, false, 0
				m.suspended, m.finished, m.callbacks = time.Time{}, time.Time{}, 0
				m.state.Store(uint32(queued))
				keep = append(keep, m)
				continue
			}
			if m.recalled && !shutdown {
				w.recordRecall()
			}
		case landed:
		// The destination resumed the original route before resolving.
		default:
			keep = append(keep, m)
			continue
		}
		if state != landed && s.view != nil {
			w.installSession(s.view)
			s.view = nil
			w.handoffStats.Restored++
		}
		m.state.Store(uint32(settled))
		w.gateway.moving.Add(-1)
		m.loginDestination(nil)
		if shutdown && state != landed {
			w.recordCancellation()
		}
		if state != landed && !shutdown {
			start := time.Now()
			s.complete(w, err)
			w.recordCallbacks(time.Since(start))
		}
	}
	clear(batch[len(keep):])
	w.relocations = append(keep, w.relocations...)
}

var errFollowSession = errors.New("golem: session target moved")

func (s *sessionMove) complete(w *Worker, err error) {
	r := s.route
	r.move = nil
	s.done(w, r.session, err)
	r.mu.Lock()
	r.notifyLocked()
	r.mu.Unlock()
}

func (w *Worker) receiveSession(m *migration) error {
	s := m.login
	dst, err := s.targetWorker()
	if err != nil {
		return err
	}
	if dst != w {
		return errFollowSession
	}
	if s.target.id != 0 {
		if _, ok := w.reg.PublishedSpace(s.target.id); !ok {
			return errFollowSession
		}
	}
	if s.route.epoch != s.epoch || s.route.move != s {
		return ErrWorkerUnavailable
	}
	if s.view != nil {
		w.installSession(s.view)
	}
	start := time.Now()
	s.complete(w, nil)
	m.callbacks += time.Since(start)
	return nil
}

func (w *Worker) drainArrivals(period time.Duration) {
	if w.arrivals.detached.Load() == 0 {
		return
	}
	start := time.Now()
	var processed bool
	defer func() {
		if processed {
			elapsed := time.Since(start)
			w.handoffStats.Batches++
			w.handoffStats.Processing += elapsed
			w.handoffStats.MaxProcessing = max(w.handoffStats.MaxProcessing, elapsed)
		}
	}()
	for !w.gateway.root.messagesStopped.Load() {
		m := w.arrivals.claim()
		if m == nil {
			return
		}
		w.arrivals.current.Store(m.id)
		claim := time.Now()
		var err error
		if m.login != nil {
			err = w.receiveSession(m)
		} else {
			err = w.land(m)
		}
		w.arrivals.current.Store(0)
		elapsed := time.Since(claim)
		w.recordArrival(m, claim, elapsed, err)
		m.resolve(err)
		processed = true
		if w.fault != nil || time.Since(start) >= period/4 {
			return
		}
	}
}
