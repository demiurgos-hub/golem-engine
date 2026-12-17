package net

import (
	"bytes"
	"testing"
	"time"
)

var (
	benchPayloads [][]byte
	benchPacket   []byte
	benchChanged  bool
)

func benchmarkFrames(n, size int) [][]byte {
	frames := make([][]byte, n)
	for i := range frames {
		frames[i] = bytes.Repeat([]byte{byte('a' + i%26)}, size)
	}
	return frames
}

func benchmarkAckMask(bits int) ackMask128 {
	var mask ackMask128
	for bit := 0; bit < bits; bit++ {
		mask.SetBit(bit)
	}
	return mask
}

func BenchmarkEventualStateDatagramPayloads(b *testing.B) {
	frames := benchmarkFrames(12, 80)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		payloads, err := EventualStateDatagramPayloads(frames)
		if err != nil {
			b.Fatal(err)
		}
		benchPayloads = payloads
	}
}

func BenchmarkEncodeDatagramPacket(b *testing.B) {
	packet := datagramPacket{
		Sequence:        1,
		Lane:            datagramLaneReliableOrdered,
		MessageID:       3,
		OrderedSequence: 4,
		Payload:         bytes.Repeat([]byte("x"), 256),
		ACK:             datagramACK{Sequence: 2, Mask: benchmarkAckMask(16)},
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		packet.Sequence = uint16(i)
		out, err := encodeDatagramPacket(packet)
		if err != nil {
			b.Fatal(err)
		}
		benchPacket = out
	}
}

func BenchmarkAppendDatagramPacket(b *testing.B) {
	packet := datagramPacket{
		Sequence:        1,
		Lane:            datagramLaneReliableOrdered,
		MessageID:       3,
		OrderedSequence: 4,
		Payload:         bytes.Repeat([]byte("x"), 256),
		ACK:             datagramACK{Sequence: 2, Mask: benchmarkAckMask(16)},
	}
	buf := make([]byte, 0, maxWebTransportDatagramBytes)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		packet.Sequence = uint16(i)
		out, err := appendDatagramPacket(buf[:0], packet)
		if err != nil {
			b.Fatal(err)
		}
		benchPacket = out
	}
}

func BenchmarkPruneEventualState(b *testing.B) {
	now := time.UnixMilli(0)
	ackMask := benchmarkAckMask(63)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		state := newDatagramProtocolState()
		state.eventualFeedback = make([]EventualStateDelivery, 0, 64)
		for packetSeq := uint16(0); packetSeq < 64; packetSeq++ {
			state.recordInFlightEventual(packetSeq, uint64(packetSeq+1), now)
		}
		b.StartTimer()
		changed, err := state.pruneEventualState(63, ackMask, now)
		if err != nil {
			b.Fatal(err)
		}
		benchChanged = changed
	}
}

func BenchmarkNextEventualStatePacketLargeQueue(b *testing.B) {
	now := time.UnixMilli(0)
	payload := bytes.Repeat([]byte("x"), 96)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		state := newDatagramProtocolState()
		var q eventualQueue
		for token := uint64(1); token <= 128; token++ {
			if ok, _, _ := q.pushOwned(token, payload, now); !ok {
				b.Fatal("queue full")
			}
		}
		b.StartTimer()
		for token := uint64(1); token <= 128; token++ {
			item, ok := q.pop()
			if !ok {
				b.Fatal("queue empty")
			}
			packet, err := state.encodeEventualItemInto(item, now, benchPacket[:0])
			if err != nil {
				b.Fatal(err)
			}
			benchPacket = packet
		}
	}
}

func BenchmarkEventualStateExpiryManyInFlight(b *testing.B) {
	now := time.UnixMilli(0)
	state := newDatagramProtocolState()
	for packetSeq := uint16(0); packetSeq < 128; packetSeq++ {
		state.recordInFlightEventual(packetSeq, uint64(packetSeq+1), now)
	}

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := state.checkEventualStateExpiry(now.Add(time.Millisecond)); err != nil {
			b.Fatal(err)
		}
	}
}
