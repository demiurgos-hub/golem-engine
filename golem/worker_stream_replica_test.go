package golem

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func TestReplicaResetStreamViews(t *testing.T) {
	for _, wrap := range []int{0, 1} {
		reg := registry.NewRegistry()
		r := &replica{sample: &sample{ReplicaView: ReplicaView{ID: 1}}}
		if err := reg.AddWithoutSpawn(r); err != nil {
			t.Fatal(err)
		}
		if _, err := reg.FlushAll(); err != nil {
			t.Fatal(err)
		}
		for _, public := range []string{"owner", "other"} {
			r.sample.full, r.sample.State = []byte("owner"), []byte(public)
			r.dirty, r.reset = true, true
			r.handle.Mark()
			var result registry.FlushResult
			slab, meta, _, err := reg.FlushAllWrappedInto(&result, nil, wrap, false, nil, nil, nil)
			if err != nil || len(result.MovementResets) != 1 || len(meta) != 1 {
				t.Fatal("missing reset", result, meta, err)
			}
			m := meta[0]
			shared := public == "owner"
			if !m.HasPub || m.HasOwnerDiff == shared || (m.AuthOff == m.PubOff) != shared {
				t.Fatal("wrong reset frame sharing", wrap, public, m)
			}
			want := []byte(public)
			if wrap != 0 {
				want = WrapEntityUpdate(want)
			}
			if !bytes.Equal(slab[m.PubOff:m.PubOff+m.PubLen], want) || shared && len(slab) != len(want) {
				t.Fatal("wrong public frame or duplicate encoding", wrap, public, slab)
			}
		}
	}
}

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

			// A reset with identical full views must still qualify for parallel submission.
			r := dst.replicas[unsupported.id]
			next := *r.sample
			next.Sequence++
			next.Revision++
			next.lastBarrier = NextMovementReset()
			dst.tick++
			if err := dst.acceptSample(&next, r.revoked); err != nil {
				t.Fatal(err)
			}
			if err := dst.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			jobs := len(dst.streamPass.jobs)
			if err := dst.publishWithStreams(); err != nil {
				t.Fatal(err)
			}
			dst.streamWakes.Flush()
			if n >= 256 && uint64(jobs) != n {
				t.Fatalf("reset queued %d concurrent jobs for %d connected recipients", jobs, n)
			}
			if got := dst.TakeReplicaStats(); got.FullRecords != n {
				t.Fatalf("reset reached %d recipients, want %d", got.FullRecords, n)
			}
		})
	}
}
