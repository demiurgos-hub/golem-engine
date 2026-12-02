package interest

import (
	"math/rand"
	"reflect"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// checkGridMatches fails unless the manager holds exactly the registry's
// entities: locals on the space-0 grid at their positions, globals apart,
// and the globals deleted since the previous call in removedGlobals.
func checkGridMatches(t *testing.T, step int, m *Manager, reg *registry.Registry, prevGlobals map[int64]struct{}) map[int64]struct{} {
	t.Helper()
	locals, globals := map[int64]struct{}{}, map[int64]struct{}{}
	for _, e := range reg.All() {
		id := e.EntityID()
		if !m.live(id) {
			t.Fatalf("step %d: live(%d) = false for a registered entity", step, id)
		}
		if e.IsGlobal() {
			globals[id] = struct{}{}
			if m.grid.Has(id) {
				t.Fatalf("step %d: global %d is on the grid", step, id)
			}
			continue
		}
		locals[id] = struct{}{}
		wx, wy := interestPosition(e)
		x, y, ok := m.grid.Position(id)
		if !ok || x != wx || y != wy {
			t.Fatalf("step %d: entity %d on grid at (%v, %v, %v), want (%v, %v)", step, id, x, y, ok, wx, wy)
		}
		if _, ok := m.grid.cells[m.grid.toCell(wx, wy)][id]; !ok || m.grid.cellOf[id] != m.grid.toCell(wx, wy) {
			t.Fatalf("step %d: entity %d is not in the cell of its position", step, id)
		}
	}
	if !reflect.DeepEqual(m.tracked, locals) || !reflect.DeepEqual(m.globals, globals) {
		t.Fatalf("step %d: tracked %v globals %v, want %v and %v", step, m.tracked, m.globals, locals, globals)
	}
	members := 0
	for _, cell := range m.grid.cells {
		members += len(cell)
	}
	if len(m.grid.positions) != len(locals) || len(m.grid.cellOf) != len(locals) || members != len(locals) {
		t.Fatalf("step %d: grid holds %d positions, %d cells, %d members, want %d", step, len(m.grid.positions), len(m.grid.cellOf), members, len(locals))
	}
	removed := map[int64]struct{}{}
	for id := range prevGlobals {
		if _, ok := reg.Get(id); !ok {
			removed[id] = struct{}{}
		}
	}
	if !reflect.DeepEqual(m.removedGlobals, removed) {
		t.Fatalf("step %d: removedGlobals %v, want %v", step, m.removedGlobals, removed)
	}
	for id := int64(1); id <= 64; id++ {
		if _, ok := reg.Get(id); !ok && m.live(id) {
			t.Fatalf("step %d: live(%d) = true for an entity not registered", step, id)
		}
	}
	if len(m.allBuf) != 0 {
		t.Fatalf("step %d: UpdateGrid kept %d entities in its scratch buffer", step, len(m.allBuf))
	}
	return globals
}

// TestUpdateGridTracksRandomChanges drives UpdateGrid through random adds,
// deletes, replacements under the same ID, moves within and across cells and
// global toggles, including steps where as many entities leave as arrive.
func TestUpdateGridTracksRandomChanges(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	reg := registry.NewRegistry()
	m := NewManager(10)
	ents := map[int64]*testEntity{}
	var prevGlobals map[int64]struct{}
	for step := 0; step < 2000; step++ {
		for n := rng.Intn(4); n > 0; n-- {
			id := int64(1 + rng.Intn(64))
			e, exists := ents[id]
			switch op := rng.Intn(6); {
			case !exists:
				e = &testEntity{id: id, x: rng.Float64() * 100, y: rng.Float64() * 100, global: rng.Intn(5) == 0}
				if err := reg.Add(e); err != nil {
					t.Fatal(err)
				}
				ents[id] = e
			case op == 0:
				reg.DeleteEntity(id)
				delete(ents, id)
			case op == 1:
				// Same ID, new entity elsewhere, within one tick.
				reg.DeleteEntity(id)
				e = &testEntity{id: id, x: rng.Float64() * 100, y: rng.Float64() * 100, global: e.global}
				if err := reg.Add(e); err != nil {
					t.Fatal(err)
				}
				ents[id] = e
			case op == 2:
				e.global = !e.global
			case op == 3:
				e.x += 0.5 // usually stays in its cell
			default:
				e.x, e.y = rng.Float64()*100, rng.Float64()*100
			}
		}
		m.UpdateGrid(reg)
		prevGlobals = checkGridMatches(t, step, m, reg, prevGlobals)
	}
}

// TestComputeDiffsSwapKeepsEntityCount deletes one entity and adds another in
// the same tick, so the registry size does not change: the deleted entity
// must still exit and the new one enter.
func TestComputeDiffsSwapKeepsEntityCount(t *testing.T) {
	reg := registry.NewRegistry()
	anchor := &testEntity{id: 1}
	old := &testEntity{id: 2, x: 3}
	oldGlobal := &testEntity{id: 3, x: 500, global: true}
	for _, e := range []*testEntity{anchor, old, oldGlobal} {
		if err := reg.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	m := NewManager(10)
	m.AssignFOI(10, anchor.id, 20, 2)
	m.UpdateGrid(reg)
	if got, want := sortedIDs(m.ComputeDiffs()[10].Entered), []int64{1, 2, 3}; !reflect.DeepEqual(got, want) {
		t.Fatalf("initial entered = %v, want %v", got, want)
	}

	reg.DeleteEntity(old.id)
	reg.DeleteEntity(oldGlobal.id)
	for _, e := range []*testEntity{{id: 4, x: -3}, {id: 5, x: 900, global: true}} {
		if err := reg.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	m.UpdateGrid(reg)
	diff := m.ComputeDiffs()[10]
	if got, want := sortedIDs(diff.Exited), []int64{2, 3}; !reflect.DeepEqual(got, want) {
		t.Fatalf("exited = %v, want %v", got, want)
	}
	if got, want := sortedIDs(diff.Entered), []int64{4, 5}; !reflect.DeepEqual(got, want) {
		t.Fatalf("entered = %v, want %v", got, want)
	}
}
