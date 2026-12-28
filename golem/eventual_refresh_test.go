package golem

import (
	"bytes"
	"slices"
	"testing"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

func TestRefreshReceiptOrdering(t *testing.T) {
	s, peer, stream, sid := replicationTestPeer(t, 8)
	e := &parityDirect{parityEntity: &parityEntity{
		slotTickEntity: slotTickEntity{interestTickEntity: interestTickEntity{id: 1, revision: 1}},
		fields:         [3]byte{1, 2, 99},
	}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	s.AssignFOI(sid, 1, 10, 0)
	step := func(streamFrames, datagrams int) {
		t.Helper()
		if err := s.runInterestTick(); err != nil {
			t.Fatal(err)
		}
		if st := s.ReplicationStats(); st.StreamBatchedFrames != streamFrames || st.DatagramBatchedFrames != datagrams {
			t.Fatalf("want %d stream, %d compact, got %+v", streamFrames, datagrams, st)
		}
	}
	read := func(want []byte) {
		t.Helper()
		if got := mustReadReliableFrame(t, stream); !bytes.Equal(got, want) {
			t.Fatalf("got %x, want %x", got, want)
		}
	}
	step(1, 0)
	read(WrapEntityUpdate(e.record([]byte{'F'}, 3)))
	s.SetOwner(1, sid)
	step(2, 0)
	read(WrapEntityUpdate(e.record([]byte{'F'}, 7)))
	read(defaultRefreshMarker)
	if len(golemnet.ClientSpaceAckControlFrame(0)) != 13 {
		t.Fatal("unexpected ACK size")
	}

	// No ACK. Continue on the stream, and do not start a parallel receipt.
	s.SetOwner(1, 0)
	step(1, 0)
	read(WrapEntityUpdate(e.record([]byte{'F'}, 3)))
	e.change(5)
	step(1, 0)
	read(WrapEntityUpdate(e.record([]byte{'D'}, 1)))
	sendRefreshAck(t, s, sid, stream)
	e.change(1)
	step(2, 0) // The first ACK covered only the grant, never the clear.
	read(WrapEntityUpdate(e.record([]byte{'D'}, 1)))
	read(defaultRefreshMarker)
	s.applySpaceAck(sid, 99)
	e.change(2)
	step(1, 0)
	read(WrapEntityUpdate(e.record([]byte{'D'}, 2)))
	sendRefreshAck(t, s, sid, stream)
	// The ACK did not cover field 2. A field-1-only compact is still unsafe.
	e.change(1)
	step(2, 0)
	read(WrapEntityUpdate(e.record([]byte{'D'}, 1)))
	acknowledgeRefreshMarker(t, s, sid, stream)
	e.change(1)
	step(0, 1)
	_ = receiveReplicationDatagram(t, peer)

	// A real move supersedes an unacknowledged resync. A late receipt
	// cannot release the real move or advance the event transition.
	s.storeEntityResync(sid, 1)
	step(2, 0)
	read(WrapEntityUpdate(e.record([]byte{'F'}, 3)))
	read(defaultRefreshMarker)
	if err := s.SetEntitySpace(1, 7); err != nil {
		t.Fatal(err)
	}
	step(1, 0)
	got := decodeServerTokens(t, mustReadReliableFrame(t, stream))
	if len(got) != 3 || got[0] != "changed:7:1" || got[2] != "settled:1" {
		t.Fatal(got)
	}
	s.applySpaceAck(sid, 0)
	if s.spaceAckPending[sid] != 1 {
		t.Fatal("refresh released real move")
	}
	s.applySpaceAck(sid, 1)
	s.storeEntityResync(sid, 1)
	step(2, 0)
	read(WrapEntityUpdate(e.record([]byte{'F'}, 3)))
	if got := decodeServerTokens(t, mustReadReliableFrame(t, stream)); !slices.Equal(got, []string{"changed:7:1", "settled:1"}) {
		t.Fatal(got)
	}
	s.applySpaceAck(sid, 1)
	if s.spaceTransitionSeq[sid] != 1 || s.sentSpace[sid] != 7 || len(s.eventualTrackers[sid].refreshes) != 0 {
		t.Fatal("receipt changed the session space, event epoch, or left an active gate")
	}
}
