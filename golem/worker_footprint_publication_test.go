package golem

import "testing"

func TestFootprintChangesPreserveReplicaBaselines(t *testing.T) {
	for _, lane := range []StateUpdateLane{StateUpdateLaneStream, StateUpdateLaneDatagram} {
		t.Run(string(lane), func(t *testing.T) {
			workers := testWorkers(t)
			src, steady, moving := workers[0], workers[1], workers[2]
			for _, w := range workers {
				w.config.StateUpdateLane = lane
			}
			e := sampledActor()
			if err := src.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			driveWorker(t, src)
			driveWorker(t, steady)
			src.TakeReplicaStats()
			first := steady.replicas[e.id].sample
			firstSeq := first.Sequence
			// Publish only the remote footprint so that the moving peer can
			// reverse before draining an exit.
			move := func(x float64, want ReplicaStats) {
				t.Helper()
				moving.footprint.include(20, Point{X: x})
				moving.publishFootprint()
				driveWorker(t, src)
				if got := src.TakeReplicaStats(); got != want {
					t.Fatalf("at %v: got %+v, want %+v", x, got, want)
				}
			}
			drain := func() {
				t.Helper()
				if err := moving.receiveReplicas(); err != nil {
					t.Fatal(err)
				}
			}
			move(-80, ReplicaStats{})
			move(-66, ReplicaStats{Samples: 1})
			drain()
			entered := moving.replicas[e.id].sample
			enteredSeq := entered.Sequence
			if enteredSeq != src.tick || first.Sequence != firstSeq || src.published[e.id].last != first {
				t.Fatal("subscription changed the previous publication or reused its ordering sequence")
			}
			move(-65, ReplicaStats{})
			move(-80, ReplicaStats{})
			exit := update{id: e.id, generation: first.Generation, seq: src.tick}
			move(-64, ReplicaStats{Samples: 1, Merged: 1})
			drain()
			moving.inbox.offerBatch([]update{exit})
			drain()
			if r := moving.replicas[e.id]; r == nil || r.sample.Sequence != src.tick {
				t.Fatal("a stale exit defeated the re-entry")
			}
			driveWorker(t, steady)
			if steady.replicas[e.id].sample != first || entered.Sequence != enteredSeq {
				t.Fatal("unchanged viewer received a publication or a retained sample was mutated")
			}

			e.revision++
			e.flushMask = visibleField
			driveWorker(t, src)
			driveWorker(t, steady)
			drain()
			for _, w := range []*Worker{steady, moving} {
				r := w.replicas[e.id]
				if !r.incremental || r.sample.baseSequence != first.Sequence || r.sample.Revision != e.revision {
					t.Fatalf("Worker %d lost the shared delta baseline: %+v", w.id, r)
				}
			}
			src.TakeReplicaStats()
			move(-80, ReplicaStats{})
			drain()
			if moving.replicas[e.id] != nil || src.published[e.id].peers.has(moving.id) {
				t.Fatal("outlying member left a stale subscription")
			}
		})
	}
}

func TestFootprintSeedFencesPriorExitAndReuse(t *testing.T) {
	ws := testWorkers(t)
	src, dst, publisher := ws[0], ws[1], ws[2]
	lead, trailer := person(1, -52), person(2, 88)
	for _, e := range []*walkingEntity{lead, trailer} {
		if err := src.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	if err := publisher.CreateEntity(person(3, 96)); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, src)
	driveWorker(t, publisher)
	lead.SetPosition(-49, 0)
	driveWorker(t, src)
	seed := src.replicas[3].sample
	driveWorker(t, publisher)
	// This exit predates the new footprint, but is newer than the seed.
	exit := update{id: 3, generation: seed.Generation, seq: publisher.tick}
	dst.inbox.offerBatch([]update{exit})
	acceptGroup(t, dst)
	driveWorker(t, dst)
	if r := dst.replicas[3]; r == nil || r.sample != seed || seed.Sequence >= exit.seq {
		t.Fatal("late exit retired an inherited third-party replica")
	}
	driveWorker(t, publisher)
	driveWorker(t, dst)
	if r := dst.replicas[3]; r == nil || r.sample.Sequence != publisher.tick {
		t.Fatal("publisher did not reconcile the inherited subscription")
	}
	dst.DeleteEntity(2)
	driveWorker(t, publisher)
	driveWorker(t, dst)
	if dst.replicas[3] != nil {
		t.Fatal("fresh exit did not retire the borrowed replica")
	}
	publisher.DeleteEntity(3)
	if err := publisher.CreateEntity(person(3, 52)); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, publisher)
	driveWorker(t, dst)
	exit.seq = publisher.tick + 1
	dst.inbox.offerBatch([]update{exit})
	driveWorker(t, dst)
	if r := dst.replicas[3]; r == nil || r.sample.Generation <= seed.Generation || r.sample.Position.X != 52 {
		t.Fatal("old subscription contaminated a replacement lifetime")
	}
}

func TestFootprintRetriesOnlyAffectedPeer(t *testing.T) {
	ws := testWorkers(t)
	src, steady, moving := ws[0], ws[1], ws[2]
	e := sampledActor()
	if err := src.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, src)
	driveWorker(t, steady)
	src.TakeReplicaStats()
	publish := func(want ReplicaStats) {
		t.Helper()
		driveWorker(t, src)
		if got := src.TakeReplicaStats(); got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		if err := moving.receiveReplicas(); err != nil {
			t.Fatal(err)
		}
	}
	saturate := func() {
		for i := range replicaLimit {
			moving.inbox.offerBatch([]update{{id: int64(i + 100)}})
		}
	}
	moving.footprint.include(20, Point{X: -54})
	moving.publishFootprint()
	saturate()
	publish(ReplicaStats{Refused: 1})
	publish(ReplicaStats{Samples: 1})
	if moving.replicas[e.id] == nil {
		t.Fatal("lost refused enter")
	}
	saturate()
	e.revision++
	e.flushMask = visibleField
	publish(ReplicaStats{Samples: 1, Refused: 1})
	driveWorker(t, steady)
	publish(ReplicaStats{Samples: 1})
	if r := moving.replicas[e.id]; r.sample.Revision != e.revision || !r.incremental {
		t.Fatal("lost refused change")
	}
	clear(moving.footprint.pending)
	moving.publishFootprint()
	saturate()
	publish(ReplicaStats{Refused: 1})
	publish(ReplicaStats{})
	if moving.replicas[e.id] != nil {
		t.Fatal("lost refused exit")
	}
}
