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

func TestAppendSessionExited(t *testing.T) {
	for _, allow := range []func(int64, int64) bool{nil, func(int64, int64) bool { return true }} {
		r := registry.NewRegistry()
		for _, id := range []int64{1, 2} {
			if err := r.Add(&testEntity{id: id}); err != nil {
				t.Fatal(err)
			}
		}
		m := NewManager(8)
		for _, sid := range []int64{30, 10, 20} {
			m.AssignFOI(sid, 1, 5, 1)
		}
		var a DiffArena
		m.UpdateGrid(r)
		m.ComputeDiffsInto(&a, allow)
		r.DeleteEntity(2)
		m.UpdateGrid(r)
		m.ComputeDiffsInto(&a, allow)
		a.AppendSessionExited(20, []int64{3, 4})
		a.AppendSessionExited(20, []int64{5})
		a.AppendSessionExited(25, []int64{6})
		a.AppendSessionExited(40, []int64{7})
		if len(a.Sessions) != 3 {
			t.Fatal(a.Sessions)
		}
		for i, sp := range a.Sessions {
			want := []int64{2}
			if i == 1 {
				want = append(want, 3, 4, 5)
			}
			if got := a.Exited[sp.ExitStart:sp.ExitEnd]; sp.SessionID != int64(10*(i+1)) || !slices.Equal(got, want) {
				t.Fatalf("span %d session %d exits %v, want %v", i, sp.SessionID, got, want)
			}
		}
	}
}
