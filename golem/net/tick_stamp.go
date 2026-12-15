package net

import "sync/atomic"

// tickStamp is the frame that leads a session's first reliable stream
// message in a tick (golem's ServerTick). A new value is set every tick, and
// sessions compare pointers to tell whether they were stamped with it.
type tickStamp struct {
	tick  uint64
	frame []byte
}

// SetTickStamp makes frame, the stamp of tick, lead the first reliable stream
// message queued for each session from now until the next call, whichever
// goroutine queues it, so every message on the stream follows the stamp of
// the tick it was queued in (or, between ticks, of the last tick that
// began). frame must not be modified afterwards. A nil frame stops stamping.
// Datagrams are never stamped.
func (l *Listener) SetTickStamp(tick uint64, frame []byte) {
	if frame == nil {
		l.tickStamp.Store(nil)
		return
	}
	l.tickStamp.Store(&tickStamp{tick: tick, frame: frame})
}

// StampSessions queues the current stamp on its own to every connected
// session that has not received it, so idle sessions still learn the tick.
func (l *Listener) StampSessions() {
	if l.tickStamp.Load() == nil {
		return
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, s := range l.sessions {
		s.queueTickStamp()
	}
}

// stampLocked returns frames led by the current stamp when the session has
// not received it yet. Called with streamMu held.
func (s *Session) stampLocked(st *tickStamp, frames [][]byte) [][]byte {
	if st == nil || st == s.lastStamp {
		return frames
	}
	s.lastStamp = st
	out := make([][]byte, 0, len(frames)+1)
	out = append(out, st.frame)
	return append(out, frames...)
}

// queueTickStamp queues the current stamp alone unless the session has it.
func (s *Session) queueTickStamp() {
	stamps := s.tickStamps
	if stamps == nil || s.isClosing() {
		return
	}
	s.streamMu.Lock()
	st := stamps.Load()
	if st == nil || st == s.lastStamp {
		s.streamMu.Unlock()
		return
	}
	s.lastStamp = st
	var single [1][]byte
	single[0] = st.frame
	ok, closed, wasEmpty := s.streamQ.push(single[:], nil, nil)
	s.streamMu.Unlock()
	if !ok {
		if !closed {
			s.closeOnQueueFailure("reliable batch", sendBufSize)
		}
		return
	}
	if wasEmpty {
		s.signalWake()
	}
}

// listenerTickStamps is the listener's current stamp, shared by its sessions.
type listenerTickStamps = atomic.Pointer[tickStamp]
