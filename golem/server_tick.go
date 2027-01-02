package golem

import "github.com/demiurgos-hub/golem-engine/golem/registry"

// AppendMovementTime appends the source tick, changed fields and optional
// component lag to a generated reliable delta.
func AppendMovementTime(data []byte, tick, mask, lag uint64) []byte {
	return registry.AppendLag(registry.AppendMovement(data, tick, mask), lag, false)
}

// WireTick returns the latest tick published for client ServerTick frames.
// It is safe to read from any goroutine and returns zero before publication
// or when SendServerTicks is off. Ordinary servers publish their simulation
// tick. Partitioned servers and all their Workers share one wire clock that
// advances independently of each simulation. Use WireTick for replicated
// action timestamps and deadlines, and Tick for local simulation durations.
func (s *Server) WireTick() uint64 {
	if s.listener == nil {
		return 0
	}
	return s.listener.WireTick()
}

// MovementTick is the authoritative wire time for generated movement writes.
// A partitioned Worker uses its scheduled step in the shared wire clock
// domain, including during long steps. Disabled timing returns zero.
func (s *Server) MovementTick() uint64 {
	if s == nil || !s.config.SendMovementSamples {
		return 0
	}
	if s.worker != nil && s.worker.partition != nil {
		if step := s.worker.movementStep.Load(); step != 0 {
			return step
		}
	}
	return s.WireTick()
}

// WireTick reads the Server's shared client clock, including across handoffs.
// It has the same concurrency and publication semantics as Server.WireTick.
func (w *Worker) WireTick() uint64 { return w.Server.WireTick() }

// beginServerTick publishes the current tick's ServerTick frame to the
// listener when ServerConfig.SendServerTicks is on. From then until the next
// tick, the first reliable stream message queued for each session, from any
// goroutine and any path (replication, world data, events, Send), is led by
// it. Called at the start of runTick, after the tick advanced.
func (s *Server) beginServerTick() {
	if s.config.SendServerTicks {
		s.listener.SetTickStamp(s.tick, WrapServerTick(s.tick, s.config.TickRate))
	}
}

// sendServerTickHeartbeats sends the ServerTick frame once per second (every
// TickRate-th tick, after replication) to the sessions that received nothing
// on the stream in that tick, so their clock estimate keeps getting samples
// while nothing changes for them.
func (s *Server) sendServerTickHeartbeats() {
	if !s.config.SendServerTicks || s.config.TickRate <= 0 || s.tick%uint64(s.config.TickRate) != 0 {
		return
	}
	s.listener.StampSessions()
}
