package golem

import (
	"fmt"
	"slices"
	"testing"

	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

type audienceEncoder struct {
	*walkingEntity
	onFull func()
}

func (e *audienceEncoder) FullUpdate() ([]byte, error) {
	if e.onFull != nil {
		e.onFull()
		e.onFull = nil
	}
	return e.walkingEntity.FullUpdate()
}

func TestPartitionAudienceWaitsForSpawn(t *testing.T) {
	for _, tc := range []struct {
		name string
		lane StateUpdateLane
	}{
		{"stream", StateUpdateLaneStream},
		{"compact", StateUpdateLaneDatagram},
		{"callback", StateUpdateLaneDatagram},
		{"orphan", StateUpdateLaneStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := audienceServer(t, tc.lane)
			src, dst := root.Workers()[0], root.Workers()[1]
			_, _, first := partitionPeer(t, src)
			_, stream, second := partitionPeer(t, dst)
			for _, id := range []int64{1, 2} {
				if err := src.CreateEntity(person(id, -51)); err != nil {
					t.Fatal(err)
				}
			}
			src.SetEntityVisibilityGroup(1, "new")
			src.SetEntityVisibilityGroup(2, "old")
			dst.JoinVisibilityGroup(second, "old")
			if err := dst.AssignFOI(second, 1, 10, 0); err != nil {
				t.Fatal(err)
			}
			driveWorker(t, src)
			driveWorker(t, dst)
			_ = mustReadReliableFrame(t, stream)
			requireAudience(t, root, 1)
			requireAudience(t, root, 2, second)

			dst.LeaveVisibilityGroup(second, "old")
			dst.JoinVisibilityGroup(second, "new")
			switch tc.name {
			case "callback":
				dst.OnUpdates(func([][]byte) { requireAudience(t, root, 1) })
			case "orphan":
				// An unrelated removed FOI forces the general map-based diff.
				dst.foiOrphanKnown[first] = map[int64]uint64{2: 1}
			}
			probe := &audienceEncoder{walkingEntity: person(3, -20)}
			probe.onFull = func() {
				done := make(chan struct{})
				go func() {
					defer close(done)
					for _, id := range []int64{1, 2} {
						if got := src.SessionsKnowing(id); len(got) != 0 {
							t.Errorf("audience for %d during flush: %v", id, got)
						}
					}
				}()
				<-done
			}
			if err := dst.CreateEntity(probe); err != nil {
				t.Fatal(err)
			}
			dst.ObserveReplication(func(ReplicationFrame) { requireAudience(t, root, 1, second) })
			driveWorker(t, dst)
			if probe.onFull != nil {
				t.Fatal("flush probe did not run")
			}
			requireAudience(t, root, 1, second)
			requireAudience(t, root, 2)
			for _, sid := range src.SessionsKnowing(1) {
				if err := src.SendServerEvent(sid, EventStream, []byte("hit")); err != nil {
					t.Fatal(err)
				}
			}
			for _, want := range []string{"full:1:1:0", "gone:2:1", "event:hit"} {
				if got := decodeServerTokens(t, mustReadReliableFrame(t, stream)); !slices.Equal(got, []string{want}) {
					t.Fatalf("got %q, want %q", got, want)
				}
			}
		})
	}
}

func TestPartitionAudiencePartialSubmission(t *testing.T) {
	for _, lane := range []StateUpdateLane{StateUpdateLaneStream, StateUpdateLaneDatagram} {
		t.Run(string(lane), func(t *testing.T) {
			root := audienceServer(t, lane)
			w := root.Workers()[0]
			_, _, first := partitionPeer(t, w)
			_, _, second := partitionPeer(t, root.Workers()[1])
			_, _, third := partitionPeer(t, root.Workers()[2])
			// Route two more viewers through w in session order.
			for i, sid := range []int64{second, third} {
				root.Workers()[i+1].unroute(sid)
				w.routeSession(root.gateway.route(sid))
			}
			large := make([]byte, netwire.MaxReliableMessageBytes+1)
			if err := w.CreateEntity(person(1, -51)); err != nil {
				t.Fatal(err)
			}
			if err := w.CreateEntity(&interestTickEntity{id: 2, x: -51, full: large}); err != nil {
				t.Fatal(err)
			}
			w.SetEntityVisibilityGroup(2, "oversize")
			w.JoinVisibilityGroup(second, "oversize")
			for _, sid := range []int64{first, second, third} {
				if err := w.AssignFOI(sid, 1, 10, 0); err != nil {
					t.Fatal(err)
				}
			}
			requireOversizedReliableFrame(t, w.runInterestTick(), large)
			requireAudience(t, root, 1, first)
			requireAudience(t, root, 2)
			if len(w.audience.queued) != 0 {
				t.Fatal("retained pending enters after failure")
			}
		})
	}
}

func TestPartitionAudienceRevokedDuringDelivery(t *testing.T) {
	for _, action := range []string{"remove FOI", "reuse ID"} {
		t.Run(action, func(t *testing.T) {
			root := audienceServer(t, StateUpdateLaneDatagram)
			src, dst := root.Workers()[0], root.Workers()[1]
			partitionPeer(t, src)
			_, _, sid := partitionPeer(t, dst)
			if err := src.CreateEntity(person(1, -51)); err != nil {
				t.Fatal(err)
			}
			if err := dst.AssignFOI(sid, 1, 10, 0); err != nil {
				t.Fatal(err)
			}
			driveWorker(t, src)
			dst.OnUpdates(func([][]byte) {
				requireAudience(t, root, 1)
				if action == "remove FOI" {
					dst.RemoveFOI(sid)
				} else {
					src.DeleteEntity(1)
					if err := src.CreateEntity(person(1, -52)); err != nil {
						t.Fatal(err)
					}
				}
			})
			driveWorker(t, dst)
			requireAudience(t, root, 1)
			dst.OnUpdates(nil)
			if action == "remove FOI" {
				if err := dst.AssignFOI(sid, 1, 10, 0); err != nil {
					t.Fatal(err)
				}
			}
			driveWorker(t, src)
			driveWorker(t, dst)
			requireAudience(t, root, 1, sid)
		})
	}
}

type farewellEntity struct {
	*walkingEntity
	remove func()
}

func (e *farewellEntity) OnRemove() { e.remove() }

func TestPartitionAudienceOnRemove(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse=%t", reuse), func(t *testing.T) {
			root := audienceServer(t, StateUpdateLaneStream)
			src, dst := root.Workers()[0], root.Workers()[1]
			_, local, first := partitionPeer(t, src)
			_, remote, second := partitionPeer(t, dst)
			e := &farewellEntity{walkingEntity: person(1, -51)}
			e.remove = func() {
				requireAudience(t, root, 1, first, second)
				for _, sid := range src.SessionsKnowing(1) {
					if err := src.SendServerEvent(sid, EventStream, []byte("farewell")); err != nil {
						t.Fatal(err)
					}
				}
				if reuse {
					err := src.CreateEntityWithSetup(person(1, -52), func(Entity) (func() error, error) {
						requireAudience(t, root, 1)
						return nil, nil
					})
					if err != nil {
						t.Fatal(err)
					}
					requireAudience(t, root, 1)
				}
			}
			if err := src.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			for w, sid := range map[*Worker]int64{src: first, dst: second} {
				if err := w.AssignFOI(sid, 1, 10, 0); err != nil {
					t.Fatal(err)
				}
			}
			driveWorker(t, src)
			driveWorker(t, dst)
			_ = mustReadReliableFrame(t, local)
			_ = mustReadReliableFrame(t, remote)
			src.DeleteEntity(1)
			requireAudience(t, root, 1)
			expectStreamEvent(t, local, "farewell")
			expectStreamEvent(t, remote, "farewell")
			if reuse {
				// Both grids still contain the prior ID. They need fresh enters,
				// and returning from the hook must not retire the replacement.
				driveWorker(t, src)
				requireAudience(t, root, 1, first)
				driveWorker(t, dst)
				requireAudience(t, root, 1, first, second)
			}
		})
	}
}
