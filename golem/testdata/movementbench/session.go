// This overlay runs packet assembly synchronously without network goroutines.
package net

import (
	"bytes"
	"time"

	"github.com/demiurgos-hub/golem-engine/internal/netwire"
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
	return s.MovementBenchInspect(ack, marker, nil, nil)
}

// MovementBenchInspect observes the actual assembled records before release.
func (s *Session) MovementBenchInspect(ack func(uint64), marker []byte, record func([]byte, uint64, uint64), reliable func([]byte)) (int, int, int, bool) {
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
		if record != nil {
			packet, err := netwire.DecodePacket(p)
			if err != nil {
				panic(err)
			}
			frames, low, timed := netwire.SplitMovementBatch(packet.Payload)
			for first := true; len(frames) > 0; first = false {
				data, rest, age, ok := netwire.NextMovementRecord(frames, first)
				if !ok {
					panic("bad record")
				}
				var tick uint64
				if timed && age != 0 && age != 65535 {
					tick = uint64(low) + 1 - uint64(age)
				}
				record(data, uint64(low), tick)
				frames = rest
			}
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
			if reliable != nil {
				reliable(frame)
			}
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
