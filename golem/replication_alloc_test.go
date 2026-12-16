//go:build !race

package golem

import "testing"

type directTickEntity struct{ slotTickEntity }

// Golem_DirectFlushSelf opts the concrete test entity into direct flushing.
func (e *directTickEntity) Golem_DirectFlushSelf() any { return e }

// Golem_AppendFlushUpdate emits a fixed public change while the entity is dirty.
func (e *directTickEntity) Golem_AppendFlushUpdate(dst []byte, h *DirtyHandle) ([]byte, uint64, error) {
	if e.flush == nil {
		h.ClearQueued()
		return dst, 0, nil
	}
	return append(dst, e.flush...), 1, nil
}

// Golem_AppendDeltaMask is unreachable for a public entity.
func (e *directTickEntity) Golem_AppendDeltaMask([]byte, uint64) ([]byte, error) {
	panic("public entity should not need a redacted delta")
}

// Race builds randomly discard sync.Pool entries. Keep transport goroutines
// out of the allocation count, but run a dirty flush and a real FOI every tick.
func TestCallbackFreeInterestArenaAllocations(t *testing.T) {
	s := NewServer(ServerConfig{CellSize: 8, StateUpdateLane: StateUpdateLaneStream})
	e := &directTickEntity{}
	e.id, e.full = 1, []byte("spawn")
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	s.AssignFOI(1, 1, 10, 1)
	if !s.reg.AllDirectReporters() {
		t.Fatal("expected a direct reporter")
	}
	if err := s.runInterestTick(); err != nil {
		t.Fatal(err)
	}
	e.flush = []byte("delta")
	tick := func() {
		e.handle.Mark()
		if err := s.runInterestTick(); err != nil {
			t.Fatal(err)
		}
	}
	// Prime both dirty queues and the slot table before measuring reuse.
	tick()
	tick()
	if n := testing.AllocsPerRun(100, tick); n != 0 {
		t.Fatalf("steady-state callback-free interest tick allocated %v times", n)
	}
	if s.ReplicationStats().DeltasFlushed != 1 || len(s.slotHot) != 1 || s.slotHot[0].AuthLenFlags == 0 {
		t.Fatal("expected a flushed delta in the arena slot table")
	}
}
