package golem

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
