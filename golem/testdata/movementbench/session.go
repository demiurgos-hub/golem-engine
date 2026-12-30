// This overlay runs packet assembly synchronously without network goroutines.
package net

import "time"

// MovementBenchPeer admits a single in-memory WebTransport session.
func (l *Listener) MovementBenchPeer(id int64, timed bool) *Session {
	s := newSession(id, nil, nil, nil)
	s.protocol = newDatagramProtocolState()
	s.actualTransport = TransportWebTransport
	s.tickStamps = &l.tickStamp
	s.movement = timed
	l.addSession(s)
	return s
}

// MovementBenchDrain assembles complete packets and returns their wire sizes.
// Drain transport state in order to isolate replication from network latency.
func (s *Session) MovementBenchDrain(ack func(uint64)) (int, int) {
	var count, size int
	for {
		item, ok := s.eventualQ.pop()
		if !ok {
			break
		}
		p, err := s.protocol.encodeEventualItemInto(item, time.Now(), s.packetScratch[:0])
		if err != nil {
			panic(err)
		}
		s.packetScratch = p
		s.protocol.inFlightEventual = s.protocol.inFlightEventual[:0]
		size += len(p)
		count++
		if item.owner != nil {
			item.owner.Release()
		}
		ack(item.token)
	}
	for {
		_, owner, ok := s.streamQ.popForPump(&s.streamPump)
		if !ok {
			break
		}
		s.streamQ.finishPump(&s.streamPump, owner)
	}
	return count, size
}
