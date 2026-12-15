package golem

import (
	"slices"
	"testing"
)

type slotTickEntity struct {
	interestTickEntity
	handle *DirtyHandle
}

func (e *slotTickEntity) BindDirtyHandle(h *DirtyHandle) bool {
	e.handle = h
	return true
}

func TestDeliverySlotBounds(t *testing.T) {
	s := NewServer(ServerConfig{CellSize: 8, StateUpdateLane: StateUpdateLaneStream})
	// A custom wrapper delivers through metadata even for valid slots.
	s.listener.SetMessageWrapper(WrapEntityUpdate)
	e := &slotTickEntity{interestTickEntity: interestTickEntity{id: 1, full: []byte("spawn")}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	if err := s.runInterestTick(); err != nil {
		t.Fatal(err)
	}
	for _, slot := range []uint32{0, 1, 1 << 31, ^uint32(0)} {
		s.reg.SetInterestSlot(e.id, slot)
		e.flush = []byte("change")
		e.handle.Mark()
		if err := s.runInterestTick(); err != nil {
			t.Fatal(err)
		}
		if len(s.slotHot) != 1 || s.slotHot[0].AuthLenFlags == 0 || s.slotOwner[0].ID != e.id {
			t.Fatalf("slot %d did not resolve: %+v", slot, s.slotHot)
		}
	}
}

func TestDeletionDuringUpdatesKeepsRemovalSnapshot(t *testing.T) {
	s := NewServer(ServerConfig{StateUpdateLane: StateUpdateLaneStream})
	var serialized, observed []RemovedEntity
	s.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) {
		serialized = append(serialized, RemovedEntity{ID: id, Revision: rev})
		return []byte("removed"), nil
	})
	s.ObserveReplication(func(f ReplicationFrame) { observed = append(observed, f.Removed...) })
	for _, id := range []int64{1, 2} {
		if err := s.CreateEntity(&interestTickEntity{id: id, revision: 10 * uint64(id), full: []byte("spawn")}); err != nil {
			t.Fatal(err)
		}
		s.SetEntityVisibilityGroup(id, "party")
	}
	if err := s.runBroadcastTick(); err != nil {
		t.Fatal(err)
	}
	s.DeleteEntity(1)
	s.OnUpdates(func([][]byte) { s.DeleteEntity(2) })
	if err := s.runBroadcastTick(); err != nil {
		t.Fatal(err)
	}
	s.OnUpdates(nil)
	if s.visibility.EntityGroup(1) != "" || s.visibility.EntityGroup(2) != "party" {
		t.Errorf("wrong visibility cleanup after first deletion")
	}
	if err := s.runBroadcastTick(); err != nil {
		t.Fatal(err)
	}
	want := []RemovedEntity{{ID: 1, Revision: 11}, {ID: 2, Revision: 21}}
	if !slices.Equal(observed, want) || !slices.Equal(serialized, want) || s.visibility.HasGroupedEntities() {
		t.Fatalf("removals observed %+v serialized %+v, want %+v", observed, serialized, want)
	}
}
