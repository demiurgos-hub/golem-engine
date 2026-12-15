package interest

import (
	"slices"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func TestInterestSlotBounds(t *testing.T) {
	r := registry.NewRegistry()
	if err := r.Add(&testEntity{id: 1}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(8)
	m.UpdateGrid(r)
	var arena DiffArena
	for _, slot := range []uint32{0, 1, 1 << 31, ^uint32(0)} {
		if got := m.IsFreshThisTick(slot); got != (slot == 0) {
			t.Fatalf("fresh(%d) = %v", slot, got)
		}
		m.AssignFOI(10, 1, 5, 1)
		m.sessions[10].anchorSlot = slot
		m.ComputeDiffsInto(&arena, nil)
		if !slices.Equal(arena.Entered, []int64{1}) || m.sessions[10].anchorSlot != 0 {
			t.Fatalf("cached slot %d failed to resolve anchor: %+v", slot, arena)
		}
		m.RemoveFOI(10)
	}
}

func TestDiffArenaResetReleasesBorrowedSlots(t *testing.T) {
	slots := []uint32{1, 2}
	a := DiffArena{Sessions: []SessionDiffSpan{{StayedDirect: slots}}}
	a.Reset()
	if len(a.Sessions) != 0 || a.Sessions[:1][0].StayedDirect != nil || !slices.Equal(slots, []uint32{1, 2}) {
		t.Fatal("reset must release the borrowed slice without modifying the session")
	}
}
