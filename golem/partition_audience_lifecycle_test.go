package golem

import (
	"fmt"
	"testing"
)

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
