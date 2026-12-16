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

type directCompactTickEntity struct {
	directTickEntity
	compact   []byte
	ownerMask uint64
}

func (e *directCompactTickEntity) Golem_DirectFlushSelf() any { return e }

func (e *directCompactTickEntity) Golem_AppendCompactFlushUpdate(dst []byte, h *DirtyHandle) ([]byte, uint64, error) {
	if e.compact == nil {
		h.ClearQueued()
		return dst, 0, nil
	}
	return append(dst, e.compact...), 1, nil
}

func (e *directCompactTickEntity) Golem_AppendCompactDeltaMask(dst []byte, mask uint64) ([]byte, error) {
	return append(dst, e.compact...), nil
}

func (e *directCompactTickEntity) PublicFullUpdate() ([]byte, error) { return e.full, nil }

func (e *directCompactTickEntity) PublicReplicationMask(mask uint64) uint64 {
	return mask &^ e.ownerMask
}

// TestCallbackFreeDatagramInterestArenaAllocations verifies that steady-state
// datagram interest replication (including owner-scoped entities whose private
// fields did not change this tick) allocates zero heap memory per tick.
func TestCallbackFreeDatagramInterestArenaAllocations(t *testing.T) {
	s := NewServer(ServerConfig{CellSize: 8, StateUpdateLane: StateUpdateLaneDatagram})
	e := &directCompactTickEntity{ownerMask: 1 << 3}
	e.id, e.full = 1, []byte("spawn")
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	s.AssignFOI(1, 1, 10, 1)
	if err := s.runInterestTick(); err != nil {
		t.Fatal(err)
	}
	e.compact = []byte{0x01, 0x02, 0x01, 0x15, 0, 0, 0, 0}
	tick := func() {
		e.handle.Mark()
		if err := s.runInterestTick(); err != nil {
			t.Fatal(err)
		}
	}
	// Prime dirty queues, compact slot table, and pooled tickSlab.
	tick()
	tick()
	if n := testing.AllocsPerRun(100, tick); n != 0 {
		t.Fatalf("steady-state callback-free datagram interest tick allocated %v times", n)
	}
	if s.ReplicationStats().DeltasFlushed != 1 || len(s.slotCompactHot) != 1 || s.slotCompactHot[0].Gen != s.compactTickGen {
		t.Fatal("expected a flushed compact delta in the arena compact slot table")
	}

	// Verify zero allocations persist with an active replication observer
	// (such as an attached Inspector agent) on the datagram arena fast path.
	var observedChanged int
	remove := s.ObserveReplication(func(f ReplicationFrame) {
		observedChanged += len(f.Changed)
	})
	defer remove()
	tick()
	tick()
	observedChanged = 0
	if n := testing.AllocsPerRun(100, tick); n != 0 {
		t.Fatalf("steady-state observed datagram interest tick allocated %v times", n)
	}
	if observedChanged != 101 { // 1 warmup + 100 measured runs inside AllocsPerRun
		t.Fatalf("observer saw %d changed entities over AllocsPerRun(100), want 101", observedChanged)
	}
}
