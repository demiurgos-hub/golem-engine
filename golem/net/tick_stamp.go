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
// Negotiated movement datagrams carry their own frozen batch tick.
func (l *Listener) SetTickStamp(tick uint64, frame []byte) {
	if frame == nil {
		l.tickStamp.Store(nil)
		return
	}
	l.tickStamp.Store(&tickStamp{tick: tick, frame: frame})
}

// WireTick returns the tick of the currently published stream stamp, or zero
// if stamping has not started or is disabled. It is safe for concurrent use.
func (l *Listener) WireTick() uint64 {
	if st := l.tickStamp.Load(); st != nil {
		return st.tick
	}
	return 0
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

// takeStampLocked selects the stamp for the next queue insertion. The caller
// holds streamMu and has already checked that tickStamps is configured.
func (s *Session) takeStampLocked() []byte {
	st := s.tickStamps.Load()
	if st == nil || st == s.lastStamp {
		return nil
	}
	s.lastStamp = st
	return st.frame
}

// queueTickStamp queues the current stamp alone unless the session has it.
func (s *Session) queueTickStamp() {
	if s.tickStamps == nil || s.isClosing() {
		return
	}
	s.streamMu.Lock()
	stamp := s.takeStampLocked()
	if stamp == nil {
		s.streamMu.Unlock()
		return
	}
	var single [1][]byte
	single[0] = stamp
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
