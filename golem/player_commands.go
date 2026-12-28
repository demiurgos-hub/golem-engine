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

// Only the session's current tick touches this queue. Pipeline a run of
// remote orders, then fence local execution on the whole run. Unordered
// inputs bypass the fence but also have to finish before OnDisconnect.
type playerSequence struct {
	pending  []playerInput
	inFlight int
	ordered  int
	sent     uint64
	last     workerMessageKey
}

func (q *playerSequence) blocked(w *Worker, cmd playerInput, a authority) bool {
	if q.ordered == 0 {
		return false
	}
	if a.worker == nil || a.worker == w {
		return true
	}
	// Consecutive orders for one lifetime share its inbox FIFO. Other
	// targets on the same Worker can join the run, even across lanes.
	return cmd.key != q.last && w.messageAuthority(q.last.id).worker != a.worker
}

type playerFailure struct {
	lane PlayerCommandLane
	err  error
}

type playerCompletions struct {
	count    int
	ordered  int
	failures []playerFailure
}

type playerTurn struct {
	route *sessionRoute
	seq   uint64 // zero for unordered inputs
}

type playerCompletion struct {
	playerTurn
	lane PlayerCommandLane
}

func (c playerCompletion) active() bool { return true }

func (c playerCompletion) complete(_ any, err error) {
	r := c.route
	r.mu.Lock()
	r.finished.count++
	if c.seq != 0 {
		r.finished.ordered++
		r.doneSeq.Store(c.seq)
	}
	if err != nil && !errors.Is(err, ErrAuthority) {
		r.finished.failures = append(r.finished.failures, playerFailure{c.lane, err})
	}
	r.notifyLocked()
	r.mu.Unlock()
}

// The inbox groups by entity lifetime, so A1 B2 A3 can arrive as A1 A3 B2.
// Build the executable prefixes in one pass over the bounded snapshot. If a
// handoff split a run, leave the suffix in the inbox with its reservations
// until the other tick has completed its part. No gameplay runs under mu.
func (m *workerMessaging) sequencePlayers() {
	var next map[*sessionRoute]uint64
	var early map[playerTurn]*workerMessage
	ready := m.batch[:0]
	for _, msg := range m.batch {
		c, ok := msg.completion.(playerCompletion)
		if !ok || c.seq == 0 {
			ready = append(ready, msg)
			continue
		}
		want := next[c.route]
		if want == 0 {
			want = c.route.doneSeq.Load() + 1
		}
		if c.seq != want {
			if early == nil {
				early = make(map[playerTurn]*workerMessage)
			}
			early[c.playerTurn] = msg
			continue
		}
		turn := c.playerTurn
		for msg != nil {
			ready = append(ready, msg)
			turn.seq++
			msg = early[turn]
			delete(early, turn)
		}
		if next == nil {
			next = make(map[*sessionRoute]uint64)
		}
		next[c.route] = turn.seq
	}
	for _, msg := range early {
		m.appendLocked(msg)
	}
	clear(m.batch[len(ready):])
	m.batch = ready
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
	if lane != PlayerCommandUnordered && (len(q.pending) != 0 || q.blocked(w, cmd, a)) {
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
	completion := playerCompletion{playerTurn: playerTurn{route: r}, lane: cmd.lane}
	if cmd.lane != PlayerCommandUnordered {
		completion.seq = q.sent + 1
	}
	err := w.queueEntityMessage(cmd.key.id, cmd.key.lifetime, func(dst *Worker, _ Entity) (any, error) {
		return nil, cmd.execute(dst, dst.messageAuthority(cmd.key.id))
	}, completion)
	if err != nil {
		if errors.Is(err, ErrAuthority) {
			return nil
		}
		return fmt.Errorf("golem: routing player command for entity %d: %w", cmd.key.id, err)
	}
	q.inFlight++
	if completion.seq != 0 {
		q.ordered++
		q.sent = completion.seq
		q.last = cmd.key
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
	q.ordered -= finished.ordered
	for _, failure := range finished.failures {
		w.reportPlayerError(r.session, failure.lane, failure.err)
	}
	for len(q.pending) != 0 {
		cmd := q.pending[0]
		var a authority
		if cmd.grant != nil {
			a = w.messageAuthority(cmd.key.id)
		}
		if q.blocked(w, cmd, a) {
			break
		}
		q.pending[0] = playerInput{}
		q.pending = q.pending[1:]
		if err := w.startPlayerCommand(r, cmd, a); err != nil {
			w.reportPlayerError(r.session, cmd.lane, err)
		}
	}
	if len(q.pending) == 0 {
		q.pending = nil
	}
}
