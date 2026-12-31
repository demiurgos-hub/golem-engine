// This overlay runs packet assembly synchronously without network goroutines.
package net

import (
	"bytes"
	"time"
)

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
	count, size, _, _ := s.MovementBenchDrainAll(ack, nil)
	return count, size
}

// MovementBenchDrainAll also counts stream bytes and detects a delivered refresh marker.
func (s *Session) MovementBenchDrainAll(ack func(uint64), marker []byte) (int, int, int, bool) {
	var count, size, stream int
	received := false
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
		frames, owner, ok := s.streamQ.popForPump(&s.streamPump)
		if !ok {
			break
		}
		for _, frame := range frames {
			stream += len(frame)
			if len(marker) != 0 && bytes.Equal(frame, marker) {
				if received {
					panic("duplicate refresh marker before receipt")
				}
				received = true
			}
		}
		s.streamQ.finishPump(&s.streamPump, owner)
	}
	return count, size, stream, received
}
