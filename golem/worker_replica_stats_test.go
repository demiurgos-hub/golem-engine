package golem

import (
	"fmt"
	"testing"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

func TestReplicaStreamAccounting(t *testing.T) {
	for _, n := range []int{1, 300} {
		t.Run(fmt.Sprintf("recipients=%d", n), func(t *testing.T) {
			workers := testWorkers(t)
			src, dst := workers[0], workers[1]
			src.config.StateUpdateLane, dst.config.StateUpdateLane = StateUpdateLaneStream, StateUpdateLaneStream
			e := sampledActor()
			if err := src.CreateEntity(e, 1); err != nil {
				t.Fatal(err)
			}
			for i := range n {
				sid := int64(i + 1)
				dst.routeSession(&sessionRoute{session: &Session{ID: sid, Transport: golemnet.TransportWebSocket}})
				if err := dst.AssignFOI(sid, e.id, 10, 0); err != nil {
					t.Fatal(err)
				}
			}
			count := func(want ReplicaStats) {
				t.Helper()
				if got := dst.TakeReplicaStats(); got != want {
					t.Fatalf("got %+v, want %+v", got, want)
				}
			}
			publish := func(mask uint64) {
				e.flushMask = mask
				e.revision++
				driveWorker(t, src)
			}
			fullBytes := uint64(len(WrapEntityUpdate(e.full)) + (n-1)*len(WrapEntityUpdate(e.publicFull)))
			driveWorker(t, src)
			driveWorker(t, dst)
			count(ReplicaStats{Initial: uint64(n), FullRecords: uint64(n), FullBytes: fullBytes})
			publish(visibleField)
			driveWorker(t, dst)
			count(ReplicaStats{StreamDeltaRecords: uint64(n), StreamDeltaBytes: uint64(n * len(WrapEntityUpdate(e.publicFlush)))})
			if n >= 256 && dst.streamPass.stats.streamBatchedFrames != n {
				t.Fatal("did not use concurrent stream submission")
			}
			publish(hiddenField)
			driveWorker(t, dst)
			count(ReplicaStats{StreamDeltaRecords: 1, StreamDeltaBytes: uint64(len(WrapEntityUpdate(e.flush)))})
			publish(visibleField)
			publish(hiddenField)
			driveWorker(t, dst)
			count(ReplicaStats{Coalesced: uint64(n), FullRecords: uint64(n), FullBytes: fullBytes})
			if src.published[e.id].last.compact != nil || dst.slotCompactHot != nil {
				t.Fatal("stream path built datagram buffers")
			}
		})
	}
}

func TestReplicaStatsOrdinaryAndRefusal(t *testing.T) {
	s := NewServer(ServerConfig{CellSize: 8})
	if got := s.Worker().TakeReplicaStats(); got != (ReplicaStats{}) {
		t.Fatal(got)
	}
	workers := testWorkers(t)
	src, dst := workers[0], workers[1]
	for i := range replicaLimit {
		dst.inbox.offerBatch([]update{{id: int64(i + 10)}})
	}
	if err := src.CreateEntity(sampledActor()); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, src)
	if got := src.TakeReplicaStats(); got != (ReplicaStats{Refused: 1}) {
		t.Fatal(got)
	}
	driveWorker(t, dst)
	driveWorker(t, src)
	if got := src.TakeReplicaStats(); got != (ReplicaStats{Samples: 1}) {
		t.Fatal(got)
	}
}
