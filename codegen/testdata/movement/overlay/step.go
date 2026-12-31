package golem

import (
	"time"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// MovementTestClock advances just the two clocks for registry tests.
func (s *Server) MovementTestClock(tick uint64) *registry.Registry {
	s.tick = tick
	s.replicationTick.Store(tick)
	s.beginServerTick()
	return s.reg
}

// MovementTestRetry builds an early recovery frame for a single recipient.
func (s *Server) MovementTestRetry(e Entity, mask uint64) ([]byte, error) {
	f, _, err := s.eventualFrameForEntity(e, eventualStateChange{id: e.EntityID(), mask: mask, retry: true})
	return f.datagram, err
}

// MovementTestPeer uses the benchmark's synchronous WebTransport queue.
func (s *Server) MovementTestPeer(id int64) *Session {
	p := s.listener.MovementBenchPeer(id, true)
	if s.interest != nil {
		s.AssignFOI(id, 3, 16, 2)
	}
	return p
}

// MovementTestFlush runs the real compact pass, leaving delivery under test control.
func (s *Server) MovementTestFlush() error {
	s.movementBatch = s.MovementTick()
	if s.interest == nil {
		return s.runBroadcastTick()
	}
	return s.runInterestTick()
}

// MovementTestDrain consumes the queues without sending receipts.
func (s *Server) MovementTestDrain(p *Session) (packets, stream int, marker bool, token uint64) {
	packets, _, stream, marker = p.MovementBenchDrainAll(func(t uint64) { token = t }, defaultRefreshMarker)
	return
}

// MovementTestAck simulates a delayed stream receipt or a lost datagram.
func (s *Server) MovementTestAck(id int64, lost uint64) {
	if lost == 0 {
		s.applySpaceAck(id, 0)
		return
	}
	s.eventualTracker(id).applySingleFeedback(golemnet.EventualStateDelivery{Token: lost}, s.reg, nil, nil)
}

// MovementTestTraffic measures per-recipient packet payloads.
func (s *Server) MovementTestTraffic(p *Session) (packets, size int, marker bool, token uint64) {
	packets, size, _, marker = p.MovementBenchDrainAll(func(t uint64) { token = t }, defaultRefreshMarker)
	return
}

// MovementTestDelivered retires a delivered token for just one client.
func (s *Server) MovementTestDelivered(id int64, token uint64) {
	s.eventualTracker(id).applySingleFeedback(golemnet.EventualStateDelivery{Token: token, Delivered: true}, s.reg, nil, nil)
}

// MovementTestReplica reports the last delta selected for the local audience.
func (w *Worker) MovementTestReplica(id int64) (uint64, bool, []byte) {
	r := w.replicas[id]
	return r.sample.clientSequence, r.incremental, r.sample.State
}

// MovementTestStep simulates a scheduled step, with a possibly newer shared wire clock.
func (w *Worker) MovementTestStep(step, wire uint64) error {
	parent := w.gateway.root
	parent.tick = wire
	parent.beginServerTick()
	w.movementStep.Store(step)
	w.movementEpoch = time.Now().Add(-time.Duration(wire-1) * (time.Second / 60))
	return w.step(1.0/60, time.Second/60)
}

// MovementTestCursor returns the last ordered reset submitted for the view.
func (s *Server) MovementTestCursor(sid, id int64) uint64 { return s.movementViews[sid][id].reset }

// MovementTestCompactPass counts passes through the compact interest arena.
func (s *Server) MovementTestCompactPass() uint32 { return s.compactTickGen }

// MovementTestEncoding exercises the same resolver used after OnUpdates.
func (s *Server) MovementTestEncoding(e Entity, mask uint64, compact bool) ([]byte, uint64, uint64, error) {
	data, fields, tick, _, err := registry.EncodeMovement(e, nil, mask, compact)
	return data, fields, tick, err
}

// MovementTestCapture runs the Worker projection encoder without sending it.
func (w *Worker) MovementTestCapture(e Entity) error {
	_, err := w.capture(e, w.AuthorityGeneration(e.EntityID()), nil)
	return err
}

// MovementTestReadBack advances real collision bodies before the replication pass.
func (s *Server) MovementTestReadBack() { s.stepCollision2D(1.0 / 60) }

// MovementTestRoute installs a connected in-memory session on one Worker.
func (w *Worker) MovementTestRoute(sid int64) *Session {
	peer := w.listener.MovementBenchPeer(sid, true)
	route := &sessionRoute{session: peer}
	w.gateway.routes.Store(sid, route)
	w.routeSession(route)
	return peer
}

// MovementTestTransfer completes a session relocation before the next diff.
func (w *Worker) MovementTestTransfer(sid int64, dst *Worker) error {
	outcome := ErrWorkerUnavailable
	if err := w.MoveSession(sid, dst.ID(), func(_ *Worker, _ *Session, err error) { outcome = err }); err != nil {
		return err
	}
	w.publishSessions()
	dst.drainArrivals(time.Second / 60)
	return outcome
}
