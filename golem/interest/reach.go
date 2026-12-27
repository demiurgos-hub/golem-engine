package interest

import "github.com/demiurgos-hub/golem-engine/golem/registry"

// Rect is a closed axis-aligned area.
type Rect struct{ MinX, MinY, MaxX, MaxY float64 }

func (r *Rect) contains(x, y float64) bool {
	return x >= r.MinX && x <= r.MaxX && y >= r.MinY && y <= r.MaxY
}

// Reach separates the interior of a region from positions that concern its
// peers. Own bounds the region. Peers cover everything other regions observe.
type Reach struct {
	Own   Rect
	Peers []Rect
}

// Within reports whether a position lies outside Own or inside any peer's
// area. Invalid coordinates are always within reach.
func (r *Reach) Within(x, y float64) bool {
	if !r.Own.contains(x, y) {
		return true
	}
	for i := range r.Peers {
		if r.Peers[i].contains(x, y) {
			return true
		}
	}
	return false
}

// AppendWithinReach appends every entity whose position at the last UpdateGrid
// is within reach, and all globals. It reports false without appending when the
// grid is stale or a custom flush may have changed a position.
func (m *Manager) AppendWithinReach(dst []registry.Entity, reg *registry.Registry, r *Reach) ([]registry.Entity, bool) {
	if !reg.AllDirectReporters() || m.spaced || m.lastReg != reg || m.lastStructVer != reg.StructVersion() {
		return dst, false
	}
	meta := m.grid.meta
	for i := range m.grid.slots {
		s := &m.grid.slots[i]
		if r.Within(s.x, s.y) && meta[i].alive {
			dst = append(dst, meta[i].source)
		}
	}
	for _, slot := range m.globalSlots {
		dst = append(dst, m.entSlots[slot].entity)
	}
	return dst, true
}
