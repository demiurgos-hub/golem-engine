package interest

import (
	"math/rand"
	"reflect"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func gridSnapshot(g *Grid) map[int64]pos {
	out := make(map[int64]pos, g.count)
	for id, slot := range g.idToSlot {
		s := g.slots[slot]
		out[id] = pos{s.x, s.y}
	}
	return out
}

func gridMemberCount(g *Grid) int {
	members := 0
	for _, cell := range g.denseCells {
		members += len(cell)
	}
	for _, cell := range g.overflow {
		members += len(cell)
	}
	return members
}

func managerTrackedSet(m *Manager) map[int64]struct{} {
	out := make(map[int64]struct{})
	for _, slot := range m.liveSlots {
		es := &m.entSlots[slot]
		if !es.global {
			out[es.id] = struct{}{}
		}
	}
	return out
}

func managerGlobalSet(m *Manager) map[int64]struct{} {
	out := make(map[int64]struct{}, len(m.globals))
	for id := range m.globals {
		out[id] = struct{}{}
	}
	return out
}

func managerGlobalsBySpaceSet(m *Manager) map[registry.SpaceID]map[int64]struct{} {
	out := make(map[registry.SpaceID]map[int64]struct{}, len(m.globalsBySpace))
	for sp, set := range m.globalsBySpace {
		s := make(map[int64]struct{}, len(set))
		for id := range set {
			s[id] = struct{}{}
		}
		out[sp] = s
	}
	return out
}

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
		_, is3D := e.(registry.Spatial3DEntity)
		wx, wy := interestPosition(e, is3D)
		x, y, ok := m.grid.Position(id)
		if !ok || x != wx || y != wy {
			t.Fatalf("step %d: entity %d on grid at (%v, %v, %v), want (%v, %v)", step, id, x, y, ok, wx, wy)
		}
		slot := m.grid.idToSlot[id]
		gs := m.grid.slots[slot]
		ck := m.grid.toCell(wx, wy)
		if (cellKey{int(gs.cx), int(gs.cy)}) != ck {
			t.Fatalf("step %d: entity %d is not in the cell of its position", step, id)
		}
		var cell []gridCellEntry
		if m.grid.inDense(ck.cx, ck.cy) {
			cell = m.grid.denseCells[m.grid.denseOffset(ck.cx, ck.cy)]
		} else {
			cell = m.grid.overflow[packCellKey(ck.cx, ck.cy)]
		}
		if int(gs.cellIdx) >= len(cell) || cell[gs.cellIdx].slot != slot || m.grid.meta[cell[gs.cellIdx].slot].id != id {
			t.Fatalf("step %d: entity %d cell entry mismatch", step, id)
		}
	}
	if gotTracked, gotGlobals := managerTrackedSet(m), managerGlobalSet(m); !reflect.DeepEqual(gotTracked, locals) || !reflect.DeepEqual(gotGlobals, globals) {
		t.Fatalf("step %d: tracked %v globals %v, want %v and %v", step, gotTracked, gotGlobals, locals, globals)
	}
	members := gridMemberCount(m.grid)
	if len(m.grid.idToSlot) != len(locals) || m.grid.Len() != len(locals) || members != len(locals) {
		t.Fatalf("step %d: grid holds %d idToSlot, %d count, %d members, want %d", step, len(m.grid.idToSlot), m.grid.Len(), members, len(locals))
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

// checkSpacedGridMatches fails unless the manager holds what a new manager
// builds from the registry (every entity on the grid or in the global set of
// its space, and nothing else) and removedGlobals holds exactly the globals
// deleted since the previous call. It returns the current globals.
func checkSpacedGridMatches(t *testing.T, step int, m *Manager, reg *registry.Registry, prevGlobals map[int64]struct{}) map[int64]struct{} {
	t.Helper()
	want := NewManager(m.grid.cellSize)
	want.UpdateGrid(reg)
	for _, c := range []struct {
		name      string
		got, want any
	}{
		{"tracked", managerTrackedSet(m), managerTrackedSet(want)},
		{"globals", managerGlobalSet(m), managerGlobalSet(want)},
		{"globalsBySpace", managerGlobalsBySpaceSet(m), managerGlobalsBySpaceSet(want)},
		{"entitySpace", m.entitySpace, want.entitySpace},
		{"spaced", m.spaced, want.spaced},
		{"space-0 positions", gridSnapshot(m.grid), gridSnapshot(want.grid)},
		{"space-0 members", gridMemberCount(m.grid), gridMemberCount(want.grid)},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Fatalf("step %d: %s = %v, want %v", step, c.name, c.got, c.want)
		}
	}
	if len(m.grids) != len(want.grids) {
		t.Fatalf("step %d: %d non-zero grids, want %d", step, len(m.grids), len(want.grids))
	}
	for space, wg := range want.grids {
		g := m.grids[space]
		if g == nil || !reflect.DeepEqual(gridSnapshot(g), gridSnapshot(wg)) || gridMemberCount(g) != gridMemberCount(wg) {
			t.Fatalf("step %d: grid of space %d does not match the registry", step, space)
		}
	}

	globals := map[int64]struct{}{}
	for _, e := range reg.All() {
		if !m.live(e.EntityID()) {
			t.Fatalf("step %d: live(%d) = false for a registered entity", step, e.EntityID())
		}
		if e.IsGlobal() {
			globals[e.EntityID()] = struct{}{}
		}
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
	if len(m.spacedBuf) != 0 || len(m.allBuf) != 0 {
		t.Fatalf("step %d: UpdateGrid kept entities in its scratch (%d, %d)", step, len(m.spacedBuf), len(m.allBuf))
	}
	return globals
}

// TestUpdateGridSpacedTracksRandomChanges drives UpdateGrid through random
// adds, deletes, replacements under the same ID (also as the other kind and in
// another space), moves within and across cells, global toggles and space
// changes, including steps where as many entities leave as arrive and steps
// that leave every entity in space 0.
func TestUpdateGridSpacedTracksRandomChanges(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	reg := registry.NewRegistry()
	m := NewManager(10)
	ents := map[int64]*testEntity{}
	randomSpace := func() registry.SpaceID { return registry.SpaceID(max(rng.Intn(5)-1, 0)) }
	add := func(id int64, global bool) {
		e := &testEntity{id: id, x: rng.Float64() * 100, y: rng.Float64() * 100, global: global}
		if err := reg.Add(e); err != nil {
			t.Fatal(err)
		}
		if space := randomSpace(); space != 0 {
			reg.SetSpace(id, space)
		}
		ents[id] = e
	}
	var prevGlobals map[int64]struct{}
	spacedSteps, plainSteps := 0, 0
	for step := 0; step < 4000; step++ {
		if step%500 == 499 {
			// Everything returns to space 0, so the next calls take the
			// single-space loop until an entity leaves again.
			for id := range ents {
				reg.SetSpace(id, 0)
			}
		}
		for n := rng.Intn(4); n > 0; n-- {
			id := int64(1 + rng.Intn(64))
			e, exists := ents[id]
			switch op := rng.Intn(8); {
			case !exists:
				add(id, rng.Intn(5) == 0)
			case op == 0:
				reg.DeleteEntity(id)
				delete(ents, id)
			case op == 1:
				// Same ID, new entity elsewhere, within one tick.
				reg.DeleteEntity(id)
				add(id, e.global != (rng.Intn(4) == 0))
			case op == 2:
				e.global = !e.global
			case op == 3:
				e.x += 0.5 // usually stays in its cell
			case op == 4:
				reg.SetSpace(id, randomSpace())
			case op == 5:
				// One leaves and another arrives: the entity count is unchanged.
				other := int64(1 + rng.Intn(64))
				if _, taken := ents[other]; !taken {
					reg.DeleteEntity(id)
					delete(ents, id)
					add(other, rng.Intn(5) == 0)
				}
			default:
				e.x, e.y = rng.Float64()*100, rng.Float64()*100
			}
		}
		if m.spaced || reg.SpacesInUse() {
			spacedSteps++
		} else {
			plainSteps++
		}
		m.UpdateGrid(reg)
		prevGlobals = checkSpacedGridMatches(t, step, m, reg, prevGlobals)
	}
	if spacedSteps < 1000 || plainSteps == 0 {
		t.Fatalf("%d spaced and %d single-space steps: the test must exercise both loops", spacedSteps, plainSteps)
	}
}
