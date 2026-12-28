package golem

import (
	"bytes"
	"errors"
	"io"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/internal/netwire"
	"github.com/demiurgos-hub/webtransport-go"
)

func partitionPeer(t *testing.T, w *Worker) (*webtransport.Session, io.Reader, int64) {
	t.Helper()
	peer, stream, id := dialReplicationPeer(t, w.Server)
	// dialReplicationPeer consumes the connect notice instead of drainMessages.
	w.routeSession(w.gateway.route(id))
	return peer, stream, id
}

func TestPartitionBroadcastScope(t *testing.T) {
	cfg := ServerConfig{Addr: freeUDPAddr(t), DevSelfSignedCert: true, CellSize: 8}
	regions := threeRegions()
	regions.Sites = regions.Sites[:2]
	root, err := NewPartitionedServer(cfg, regions)
	if err != nil {
		t.Fatal(err)
	}
	startReplicationListener(t, root)
	a, b := root.Workers()[0], root.Workers()[1]
	local, localStream, _ := partitionPeer(t, a)
	remote, remoteStream, remoteID := partitionPeer(t, b)
	wsHTTP := httptest.NewServer(root.WebSocketHandler())
	t.Cleanup(wsHTTP.Close)
	ws := newSpaceClient(t, mustDialGameClient(t, "ws"+wsHTTP.URL[4:]))
	select {
	case m := <-a.msgQueue:
		a.routeSession(root.gateway.route(m.sess.ID))
	case <-time.After(3 * time.Second):
		t.Fatal("no WebSocket admission")
	}

	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	packet := func(peer *webtransport.Session, lane netwire.Lane, want []byte) {
		t.Helper()
		p, err := netwire.DecodePacket(receiveReplicationDatagram(t, peer))
		check(err)
		if p.Lane != lane || !bytes.Equal(p.Payload, want) {
			t.Fatalf("got lane %d %q, want %d %q", p.Lane, p.Payload, lane, want)
		}
		if lane != netwire.LaneUnreliable {
			ackAllPackets(t, peer, p.Sequence)
		}
	}
	for _, tc := range []struct {
		lane      netwire.Lane
		event     EventDelivery
		broadcast func(*Server, []byte) error
		send      func(*Server, int64, []byte) error
	}{
		{netwire.LaneUnreliable, EventUnreliable, (*Server).BroadcastUnreliable, (*Server).SendUnreliable},
		{netwire.LaneReliableUnordered, EventReliableUnordered, (*Server).BroadcastReliableUnordered, (*Server).SendReliableUnordered},
		{netwire.LaneReliableOrdered, EventReliableOrdered, (*Server).BroadcastReliableOrdered, (*Server).SendReliableOrdered},
	} {
		check(tc.broadcast(a.Server, []byte("local")))
		packet(local, tc.lane, []byte("local"))
		check(tc.send(a.Server, remoteID, []byte("target")))
		packet(remote, tc.lane, []byte("target"))
		check(tc.broadcast(root, []byte("parent")))
		packet(local, tc.lane, []byte("parent"))
		packet(remote, tc.lane, []byte("parent"))
		check(a.BroadcastServerEvent(tc.event, []byte("fallback")))
		packet(local, tc.lane, netwire.AppendEventRecord(nil, []byte("fallback")))
		check(root.BroadcastServerEvent(tc.event, []byte("all")))
		packet(local, tc.lane, netwire.AppendEventRecord(nil, []byte("all")))
		packet(remote, tc.lane, netwire.AppendEventRecord(nil, []byte("all")))
	}
	root.World.Set(&sessionWorldData{name: "map", payload: []byte("map")})
	check(a.Broadcast([][]byte{[]byte("entity")}))
	check(a.BroadcastEvent(WrapServerEvent([]byte("raw"))))
	check(a.BroadcastServerEvent(EventStream, []byte("local")))
	check(a.Space(0).BroadcastServerEvent(EventStream, []byte("space")))
	check(a.PushWorldData("map"))
	check(a.SendServerEvent(remoteID, EventStream, []byte("target")))
	check(root.BroadcastServerEvent(EventStream, []byte("end")))
	want := []string{"entity", "event:raw", "event:local", "event:space", "world:map", "event:end"}
	for _, token := range want {
		if got := decodeServerTokens(t, mustReadReliableFrame(t, localStream)); !slices.Equal(got, []string{token}) {
			t.Fatalf("local got %q, want %s", got, token)
		}
	}
	expectStreamEvent(t, remoteStream, "target")
	expectStreamEvent(t, remoteStream, "end")
	if got := readSpaceTokens(t, ws); !slices.Equal(got, append(slices.Repeat([]string{"event:fallback", "event:all"}, 3), want...)) {
		t.Fatalf("WebSocket fallback got %q", got)
	}
}

func TestPartitionBroadcastValidation(t *testing.T) {
	ws, err := NewPartitionedServer(ServerConfig{CellSize: 8, Transport: TransportWebSocket, StateUpdateLane: StateUpdateLaneStream}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	wt := testWorkers(t)[0]
	oversize := make([]byte, netwire.MaxDatagramBytes+1)
	for _, tc := range []struct {
		broadcast   func(*Server, []byte) error
		unsupported error
	}{
		{(*Server).BroadcastUnreliable, golemnet.ErrUnreliableNotSupported},
		{(*Server).BroadcastReliableUnordered, golemnet.ErrReliableDatagramsNotSupported},
		{(*Server).BroadcastReliableOrdered, golemnet.ErrReliableDatagramsNotSupported},
	} {
		if err := tc.broadcast(ws.Workers()[0].Server, oversize); !errors.Is(err, tc.unsupported) {
			t.Fatalf("WebSocket admission got %v, want %v", err, tc.unsupported)
		}
		if err := tc.broadcast(wt.Server, oversize); err == nil || errors.Is(err, tc.unsupported) {
			t.Fatalf("empty Worker skipped size check: %v", err)
		}
	}
}
