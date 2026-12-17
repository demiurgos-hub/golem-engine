package golem

import (
	"bytes"
	"testing"
	"time"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

type stalledWriter struct{ entered, resume chan struct{} }

func (w stalledWriter) Release() {
	close(w.entered)
	<-w.resume
}

// Stall a real writer between encoding its first packet and writing it.
// This keeps queue pressure independent of the OS and QUIC send buffers.
func TestInterestDatagramRejectedPacketAccounting(t *testing.T) {
	for _, tc := range []struct {
		name              string
		ordinary          bool
		packets, accepted int
	}{
		{"fast", false, 1, 0},
		{"split", false, 2, 1},
		{"ordinary", true, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, stream, sid := replicationTestPeer(t, 8)
			healthy, otherStream, otherID := dialReplicationPeer(t, s)
			if tc.ordinary {
				s.OnUpdates(func([][]byte) {})
			}
			var entities []*directCompactContractEntity
			for i := range tc.packets {
				e := &directCompactContractEntity{
					slotTickEntity: slotTickEntity{interestTickEntity: interestTickEntity{id: int64(i + 1), full: []byte("spawn"), revision: 1}},
					authCompact:    bytes.Repeat([]byte{byte(i + 1)}, 700),
				}
				if err := s.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
				entities = append(entities, e)
			}
			s.AssignFOI(sid, 1, 10, 1)
			s.AssignFOI(otherID, 1, 10, 1)
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			for _, e := range entities {
				mustReadReliableFrame(t, stream)
				mustReadReliableFrame(t, otherStream)
				e.flush = []byte("changed")
				e.dirtyMask = 1
				e.revision++
				e.handle.Mark()
			}
			slow := s.listener.AppendSessionEntries(nil)[0].Session
			if slow.ID != sid {
				t.Fatal("wrong session")
			}
			stall := stalledWriter{make(chan struct{}), make(chan struct{})}
			defer close(stall.resume)
			if err := s.listener.SendEventualSlabOwned(sid, 999, []byte("x"), []golemnet.SlabFrame{{Len: 1}}, stall); err != nil {
				t.Fatal(err)
			}
			select {
			case <-stall.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("writer never started")
			}
			const limit = 512
			for i := range limit - tc.accepted {
				if err := slow.SendEventualState(uint64(i+1000), []byte("x")); err != nil {
					t.Fatal(err)
				}
			}
			if depth := slow.OutboundSnapshot(time.Now()).EventualQueued; depth != limit-tc.accepted {
				t.Fatalf("unexpected queue depth %d", depth)
			}
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			if !slow.IsClosing() {
				t.Fatal("queue overflow did not close the slow client")
			}
			if got := s.eventualTrackers[sid].inFlightCount(); got != tc.accepted {
				t.Fatalf("slow client has %d tokens, want %d", got, tc.accepted)
			}
			if _, found := s.eventualTrackers[sid].inFlightChangesForToken(uint64(tc.accepted + 1)); found {
				t.Fatal("rejected token retained")
			}
			if got := s.eventualTrackers[otherID].inFlightCount(); got != tc.packets {
				t.Fatalf("healthy client has %d tokens, want %d", got, tc.packets)
			}
			want := tc.packets + tc.accepted
			if stats := s.ReplicationStats(); stats.DatagramWirePayloads != want || stats.DatagramBatchedFrames != want {
				t.Fatalf("stats %+v, want %d queued packets and frames", stats, want)
			}
			for range tc.packets {
				receiveReplicationDatagram(t, healthy)
			}
		})
	}
}
