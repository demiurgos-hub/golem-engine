package golem

// serverTickClock is the per-tick state of ServerConfig.SendServerTicks.
// Tick goroutine only.
type serverTickClock struct {
	frame []byte             // this tick's ServerTick frame, nil when off
	tick  uint64             // the tick frame was built for
	sent  map[int64]struct{} // sessions whose stream batch carried frame
}

// serverTickFrame returns the ServerTick frame of the current tick, built
// once per tick, or nil when SendServerTicks is off. A frame is never
// reused: queued batches keep referring to it until they are written.
func (s *Server) serverTickFrame() []byte {
	if !s.config.SendServerTicks {
		return nil
	}
	c := &s.serverTicks
	if c.frame == nil || c.tick != s.tick {
		c.frame = WrapServerTick(s.tick, s.config.TickRate)
		c.tick = s.tick
		clear(c.sent)
	}
	return c.frame
}

// withServerTick puts the current tick's ServerTick frame before a session's
// replication frames, so the session knows which tick they come from. A
// later batch of the same tick goes without it: the stream is ordered and the
// client keeps the tick until the next frame.
func (s *Server) withServerTick(sessionID int64, frames [][]byte) [][]byte {
	frame := s.serverTickFrame()
	if frame == nil || len(frames) == 0 {
		return frames
	}
	if _, sent := s.serverTicks.sent[sessionID]; sent {
		return frames
	}
	if s.serverTicks.sent == nil {
		s.serverTicks.sent = make(map[int64]struct{})
	}
	s.serverTicks.sent[sessionID] = struct{}{}
	out := make([][]byte, 0, len(frames)+1)
	out = append(out, frame)
	return append(out, frames...)
}

// sendServerTickHeartbeats sends the ServerTick frame once per second (every
// TickRate-th tick, after replication) to the sessions that received no
// stream batch in that tick, so their clock estimate keeps getting samples
// while nothing changes for them.
func (s *Server) sendServerTickHeartbeats() {
	if !s.config.SendServerTicks || s.config.TickRate <= 0 || s.tick%uint64(s.config.TickRate) != 0 {
		return
	}
	frame := s.serverTickFrame()
	for _, sid := range s.listener.SessionIDs() {
		if _, sent := s.serverTicks.sent[sid]; sent {
			continue
		}
		// A failed send means the session is going away; its disconnect
		// follows through the usual path.
		_ = s.listener.SendBatch(sid, [][]byte{frame})
	}
}
