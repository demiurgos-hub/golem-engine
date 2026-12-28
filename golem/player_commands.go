package golem

import (
	"errors"
	"fmt"
	"sync/atomic"
)

// ErrPlayerCommandHandler reports a missing generated router or gameplay handler.
var ErrPlayerCommandHandler = errors.New("golem: missing player command handler")

// PlayerCommandLane identifies the input hook used by generated Go bindings.
type PlayerCommandLane uint8

const (
	PlayerCommandStream PlayerCommandLane = iota
	PlayerCommandOrdered
	PlayerCommandUnordered
)

type playerCommandRouter struct {
	dispatch func(int64, Entity, any) error
	report   func(*Session, PlayerCommandLane, error)
}

// HasPlayerCommandRouter reports whether this Worker already has a command
// dispatcher. Generated routers use it during initialization before Run.
func (s *Server) HasPlayerCommandRouter() bool {
	return s.worker != nil && s.worker.players.dispatch != nil
}

// SetPlayerCommandRouter installs the generated Go dispatch and error hooks on
// this Worker before Run. Dispatch runs on the target's tick. Asynchronous
// errors return to the session's current Worker, including after a handoff.
func (s *Server) SetPlayerCommandRouter(dispatch func(int64, Entity, any) error, report func(*Session, PlayerCommandLane, error)) {
	if s.Partitioned() && s.worker != nil {
		s.worker.players = playerCommandRouter{dispatch, report}
	}
}

// A fresh grant on every ownership change distinguishes A -> B -> A. Keep
// the same cell through withdrawal and adoption, including the interval in
// which neither registry can provide a current owner to a third Worker.
type playerControl struct {
	grant atomic.Pointer[playerGrant]
}

type playerGrant struct{ sessionID int64 }

// Called under interestMu at publication and by SetOwner.
func (c *playerControl) set(id int64) {
	if id == 0 {
		c.grant.Store(nil)
	} else if old := c.grant.Load(); old == nil || old.sessionID != id {
		c.grant.Store(&playerGrant{id})
	}
}

const playerCommandCapacity = 256

type playerInput struct {
	key   workerMessageKey // zero for session commands
	grant *playerGrant
	lane  PlayerCommandLane
	value any
}

// Only the session's current tick touches this queue. One outstanding ordered
// execution fences all following ordered inputs, including session commands.
// Unordered inputs bypass it but also have to finish before OnDisconnect.
type playerSequence struct {
	pending  []playerInput
	inFlight int
	waiting  bool
}

type playerFailure struct {
	lane PlayerCommandLane
	err  error
}

type playerCompletions struct {
	count    int
	ordered  bool
	failures []playerFailure
}

type playerCompletion struct {
	route *sessionRoute
	lane  PlayerCommandLane
}

func (c playerCompletion) active() bool { return true }

func (c playerCompletion) complete(_ any, err error) {
	r := c.route
	r.mu.Lock()
	r.finished.count++
	if c.lane != PlayerCommandUnordered {
		r.finished.ordered = true
	}
	if err != nil && !errors.Is(err, ErrAuthority) {
		r.finished.failures = append(r.finished.failures, playerFailure{c.lane, err})
	}
	r.notifyLocked()
	r.mu.Unlock()
}

// RoutePlayerCommand admits one freshly decoded command from the session's
// current tick in a partitioned game. Generated bindings pass the authenticated
// sender, a positive target ID (zero only for session commands), and transfer
// ownership of the decoded payload. Unauthorized or obsolete inputs are ignored.
// A nil result does not imply execution. Ordered inputs can wait on another
// Worker, and failures after admission go to the session's error hook.
func (s *Server) RoutePlayerCommand(senderID, entityID int64, command any, lane PlayerCommandLane) error {
	w := s.worker
	if w == nil || w.partition == nil {
		return ErrWorkerUnavailable
	}
	r := w.localSessions[senderID]
	if r == nil || senderID <= 0 {
		return nil
	}
	cmd := playerInput{lane: lane, value: command}
	var a authority
	if entityID != 0 {
		a = w.messageAuthority(entityID)
		if a.worker == nil {
			return nil
		}
		cmd.grant = a.control.grant.Load()
		if cmd.grant == nil || cmd.grant.sessionID != senderID {
			return nil
		}
		cmd.key = workerMessageKey{entityID, a.lifetime}
	}
	q := &r.commands
	if lane != PlayerCommandUnordered && (q.waiting || len(q.pending) != 0) {
		if q.inFlight+len(q.pending) >= playerCommandCapacity {
			return fmt.Errorf("%w: player command backlog for session %d", ErrWorkerBusy, senderID)
		}
		q.pending = append(q.pending, cmd)
		return nil
	}
	return w.startPlayerCommand(r, cmd, a)
}

func (w *Worker) startPlayerCommand(r *sessionRoute, cmd playerInput, a authority) error {
	if cmd.grant == nil {
		return w.dispatchPlayerCommand(r.session.ID, nil, cmd.value)
	}
	if a.worker == w {
		return cmd.execute(w, a)
	}
	if a.worker == nil || a.lifetime != cmd.key.lifetime || a.control.grant.Load() != cmd.grant {
		return nil
	}
	q := &r.commands
	if q.inFlight+len(q.pending) >= playerCommandCapacity {
		return fmt.Errorf("%w: player command backlog for session %d", ErrWorkerBusy, r.session.ID)
	}
	err := w.queueEntityMessage(cmd.key.id, cmd.key.lifetime, func(dst *Worker, _ Entity) (any, error) {
		return nil, cmd.execute(dst, dst.messageAuthority(cmd.key.id))
	}, playerCompletion{r, cmd.lane})
	if err != nil {
		if errors.Is(err, ErrAuthority) {
			return nil
		}
		return fmt.Errorf("golem: routing player command for entity %d: %w", cmd.key.id, err)
	}
	q.inFlight++
	if cmd.lane != PlayerCommandUnordered {
		q.waiting = true
	}
	return nil
}

// The receiving tick holds authority. Check the registry and the original
// grant immediately before handing the local entity to the generated router.
func (cmd playerInput) execute(w *Worker, a authority) error {
	senderID := cmd.grant.sessionID
	target, ok := w.OwnedEntity(cmd.key.id, senderID)
	if !ok || a.worker != w || a.lifetime != cmd.key.lifetime || a.control.grant.Load() != cmd.grant {
		return nil
	}
	return w.dispatchPlayerCommand(senderID, target, cmd.value)
}

func (w *Worker) dispatchPlayerCommand(senderID int64, target Entity, value any) error {
	if w.players.dispatch == nil {
		return fmt.Errorf("%w for %T on Worker %d", ErrPlayerCommandHandler, value, w.id)
	}
	return w.players.dispatch(senderID, target, value)
}

func (w *Worker) reportPlayerError(sess *Session, lane PlayerCommandLane, err error) {
	if w.players.report != nil {
		w.players.report(sess, lane, err)
	} else {
		sess.LogCommandError(err)
	}
}

func (w *Worker) resumePlayerCommands(r *sessionRoute, finished playerCompletions) {
	q := &r.commands
	q.inFlight -= finished.count
	if finished.ordered {
		q.waiting = false
	}
	for _, failure := range finished.failures {
		w.reportPlayerError(r.session, failure.lane, failure.err)
	}
	for !q.waiting && len(q.pending) != 0 {
		cmd := q.pending[0]
		q.pending[0] = playerInput{}
		q.pending = q.pending[1:]
		var a authority
		if cmd.grant != nil {
			a = w.messageAuthority(cmd.key.id)
		}
		if err := w.startPlayerCommand(r, cmd, a); err != nil {
			w.reportPlayerError(r.session, cmd.lane, err)
		}
	}
	if len(q.pending) == 0 {
		q.pending = nil
	}
}
