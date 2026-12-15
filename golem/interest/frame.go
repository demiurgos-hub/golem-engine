package interest

import (
	"math/bits"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// frameGrid is rebuilt in linear time for busy single-space worlds. It keeps
// coordinates next to the cell links. The tables scale with live population,
// never the largest entity ID or the dimensions of the map.
type frameGrid struct {
	points []framePoint
	cells  []int
	ids    []int
}

type framePoint struct {
	pos
	cell  cellKey
	id    int64
	next  int
	mark  int64
	state uint8
}

func (f *frameGrid) reset(n int) {
	size := 1 << bits.Len(uint(n)*2)
	f.points = slices.Grow(f.points[:0], n+1)[:n+1]
	f.cells = slices.Grow(f.cells[:0], size)[:size]
	f.ids = slices.Grow(f.ids[:0], size)[:size]
	clear(f.cells)
	clear(f.ids)
}

func (f *frameGrid) bucket(c cellKey) int {
	return (c.cx*73856093 ^ c.cy*19349663) & (len(f.cells) - 1)
}

func (f *frameGrid) find(id int64) *framePoint {
	mask := len(f.ids) - 1
	for slot := int(id) & mask; ; slot = (slot + 1) & mask {
		i := f.ids[slot]
		if i == 0 {
			return nil
		}
		if f.points[i].id == id {
			return &f.points[i]
		}
	}
}

// UpdateDiffs refreshes interest and computes diffs for a server tick. As
// with ComputeDiffsFiltered the caller must consume the result before the next
// pass. The internal known sets must only be read by the caller.
func (m *Manager) UpdateDiffs(reg *registry.Registry, allow func(int64, int64) bool) map[int64]*Diff {
	if len(m.fois) >= 16 && !m.spaced && len(m.sessionSpace) == 0 && !reg.SpacesInUse() && m.buildFrame(reg) {
		for sid, foi := range m.fois {
			m.frameDiff(sid, foi, allow)
		}
		return m.diffs
	}
	m.UpdateGrid(reg)
	return m.ComputeDiffsFiltered(allow)
}

func (m *Manager) buildFrame(reg *registry.Registry) bool {
	m.allBuf = reg.AppendAll(m.allBuf[:0])
	defer func() { clear(m.allBuf); m.allBuf = m.allBuf[:0] }()
	if reg.SpacesInUse() {
		return false
	}
	f := &m.frame
	f.reset(len(m.allBuf))
	for j, e := range m.allBuf {
		if e.IsGlobal() {
			return false
		}
		id := e.EntityID()
		x, y := interestPosition(e)
		cell := m.grid.toCell(x, y)
		b := f.bucket(cell)
		i := j + 1
		f.points[i] = framePoint{id: id, pos: pos{x, y}, cell: cell, next: f.cells[b]}
		f.cells[b] = i
		slot := int(id) & (len(f.ids) - 1)
		for f.ids[slot] != 0 {
			slot = (slot + 1) & (len(f.ids) - 1)
		}
		f.ids[slot] = i
	}
	for _, foi := range m.fois {
		if f.find(foi.EntityID) == nil || foi.Radius < 0 || foi.Margin < 0 {
			return false
		}
	}
	return true
}

func (m *Manager) frameDiff(sid int64, foi *FOI, allow func(int64, int64) bool) {
	f := &m.frame
	center := f.find(foi.EntityID)
	known := m.known[sid]
	scratch := m.diffFor(sid)
	d := &scratch.diff
	// Stamp only the previous audience. One point table serves every session.
	prev := scratch.previous
	if !scratch.valid {
		prev = prev[:0]
		for id := range known {
			prev = append(prev, id)
		}
	}
	for _, id := range prev {
		if p := f.find(id); p != nil {
			p.mark = sid
			p.state = 1
		}
	}
	radius := foi.Radius + foi.Margin
	enter2, exit2 := foi.Radius*foi.Radius, radius*radius
	lo := m.grid.toCell(center.x-radius, center.y-radius)
	hi := m.grid.toCell(center.x+radius, center.y+radius)
	for cx := lo.cx; cx <= hi.cx; cx++ {
		for cy := lo.cy; cy <= hi.cy; cy++ {
			key := cellKey{cx, cy}
			for i := f.cells[f.bucket(key)]; i != 0; i = f.points[i].next {
				p := &f.points[i]
				if p.cell != key {
					continue
				}
				dx, dy := p.x-center.x, p.y-center.y
				dist := dx*dx + dy*dy
				if !(dist <= exit2) {
					continue
				}
				if p.mark == sid && p.state == 1 {
					if allow == nil || allow(sid, p.id) {
						p.state = 2
						d.Stayed = append(d.Stayed, p.id)
					}
				} else if dist <= enter2 && (allow == nil || allow(sid, p.id)) {
					known[p.id] = struct{}{}
					d.Entered = append(d.Entered, p.id)
				}
			}
		}
	}
	for _, id := range prev {
		if p := f.find(id); p == nil || p.state != 2 {
			delete(known, id)
			d.Exited = append(d.Exited, id)
		}
	}
	scratch.previous = append(append(prev[:0], d.Stayed...), d.Entered...)
	scratch.valid = true
}
