package golem

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

func TestReplicaFullStreamSubmission(t *testing.T) {
	for _, recipients := range []int{2, 300} {
		t.Run(fmt.Sprint(recipients), func(t *testing.T) {
			workers := testWorkers(t)
			dst, src := workers[0], workers[1]
			src.config.StateUpdateLane, dst.config.StateUpdateLane = StateUpdateLaneStream, StateUpdateLaneStream
			root := dst.gateway.root
			http := httptest.NewServer(root.WebSocketHandler())
			defer http.Close()
			client := mustDialGameClient(t, "ws"+http.URL[4:])
			defer client.CloseNow()
			var first int64
			select {
			case m := <-dst.msgQueue:
				first = m.sess.ID
				dst.routeSession(root.gateway.route(first))
			case <-time.After(3 * time.Second):
				t.Fatal("no WebSocket admission")
			}

			coalesced, grant, unsupported, delta := sampledActor(), sampledActor(), sampledActor(), sampledActor()
			for i, e := range []*ownerScopedTickEntity{coalesced, grant, unsupported, delta} {
				e.id, e.x = int64(i+1), -49
				e.publicFull = e.full
				if err := src.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
			}
			for i := range recipients {
				sid := first + int64(i)
				if i != 0 {
					dst.routeSession(&sessionRoute{session: &Session{ID: sid, Transport: golemnet.TransportWebSocket}})
				}
				if err := dst.AssignFOI(sid, coalesced.id, 10, 0); err != nil {
					t.Fatal(err)
				}
			}
			driveWorker(t, src)
			driveWorker(t, dst)
			if got := dst.TakeReplicaStats(); got.Initial != uint64(4*recipients) {
				t.Fatal(got)
			}

			coalesced.flushMask, delta.flushMask = visibleField, visibleField
			coalesced.revision++
			driveWorker(t, src)
			coalesced.revision++
			delta.revision++
			unsupported.revision++
			if !src.SetOwner(grant.id, first) {
				t.Fatal("grant")
			}
			driveWorker(t, src)

			// Lose a recipient after admission, before submission. Leave its
			// route in the tick's recipient list to exercise queue rejection.
			client.CloseNow()
			waitForSessionIDs(t, root, 0)
			dst.tick++
			if err := dst.receiveReplicas(); err != nil {
				t.Fatal(err)
			}
			if err := dst.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			if recipients >= 256 && len(dst.streamPass.jobs) != recipients {
				t.Fatalf("queued %d concurrent jobs for %d recipients", len(dst.streamPass.jobs), recipients)
			}
			if err := dst.publishWithStreams(); err != nil {
				t.Fatal(err)
			}
			dst.streamWakes.Flush()
			n := uint64(recipients - 1)
			want := ReplicaStats{
				FullRecords: 3 * n, FullBytes: 3 * n * uint64(len(WrapEntityUpdate(coalesced.full))),
				Coalesced: n, Ownership: n, Unsupported: n,
				StreamDeltaRecords: n, StreamDeltaBytes: n * uint64(len(WrapEntityUpdate(delta.publicFlush))),
			}
			if got := dst.TakeReplicaStats(); got != want {
				t.Fatalf("accepted replica traffic %+v, want %+v", got, want)
			}
			if got := dst.ReplicationStats(); got.StreamBatchedFrames != 4*int(n) || got.StreamWireMsgs != int(n) {
				t.Fatalf("accepted frames %+v", got)
			}

			// Even equal full views must suppress a coalesced private-only
			// refresh for everyone except the owner, who has disconnected.
			grant.flushMask = hiddenField
			for range 2 {
				grant.revision++
				driveWorker(t, src)
			}
			driveWorker(t, dst)
			if got := dst.TakeReplicaStats(); got != (ReplicaStats{}) {
				t.Fatalf("private refresh escaped to public sessions: %+v", got)
			}
		})
	}
}
