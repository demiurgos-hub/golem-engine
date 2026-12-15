package interest

import (
	"math"
	"math/bits"
	"runtime"
	"slices"
	"sync"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// Nearby entities usually move only a small fraction of a cell in a tick.
// Reuse a conservative neighbor list while BOTH endpoints remain within
// pad of their reference positions. Check exact distances at the boundary.
// Teleports, spawns and deletions do not have to wait for the next rebuild.
type frameGrid struct {
	snapshot    []registry.InterestPoint
	points      []framePoint // stable indices until the epoch changes, zero is empty
	cells, ids  []int
	rows        []int // last point index at each registry offset, checked against the live ID
	changed     []pos
	tick, epoch uint64
	pad         float64
	views       []frameView
}

type frameView struct {
	sid     int64
	foi     *FOI
	anchor  int
	known   map[int64]struct{}
	scratch *diffScratch
}

func (f *frameGrid) invalidateViews() {
	clear(f.views)
	f.views = f.views[:0]
}

type framePoint struct {
	pos
	ref  pos
	id   int64
	live uint64
	next int
	cell cellKey
}

type neighborhood struct {
	epoch      uint64
	foi        *FOI
	center     pos
	candidates []neighbor
	stable     int // prefix of Stayed guaranteed inside the exit radius
}

type neighbor struct {
	index int
	known bool
}

func dist2(a, b pos) float64 {
	x, y := a.x-b.x, a.y-b.y
	return x*x + y*y
}

func (f *frameGrid) reset(n int) {
	size := 1 << bits.Len(uint(n)*2)
	f.points = slices.Grow(f.points[:0], n+1)[:1]
	f.cells = slices.Grow(f.cells[:0], size)[:size]
	f.ids = slices.Grow(f.ids[:0], size)[:size]
	clear(f.ids)
	clear(f.rows[:cap(f.rows)])
	f.epoch++
}

func (f *frameGrid) bucket(c cellKey) int {
	return (c.cx*73856093 ^ c.cy*19349663) & (len(f.cells) - 1)
}

func (f *frameGrid) slot(id int64) int {
	mask := len(f.ids) - 1
	for slot := int(uint64(id)*0x9e3779b97f4a7c15>>32) & mask; ; slot = (slot + 1) & mask {
		i := f.ids[slot]
		if i == 0 || f.points[i].id == id {
			return slot
		}
	}
}

// UpdateDiffs refreshes interest and computes diffs for a server tick. As
// with ComputeDiffsFiltered, consume the result before the next pass. The
// known sets and returned diffs must be treated as read-only.
func (m *Manager) UpdateDiffs(reg *registry.Registry, allow func(int64, int64) bool) map[int64]*Diff {
	if len(m.fois) >= 16 && !m.spaced && len(m.sessionSpace) == 0 && !reg.SpacesInUse() && m.buildFrame(reg) {
		views := m.frame.views
		// Only session-local sets and scratch are writable. No user policy
		// callbacks run on workers. Join before publishing any results.
		if allow != nil || len(views) < 512 || runtime.GOMAXPROCS(0) < 2 {
			m.diffViews(views, allow)
		} else {
			m.parallelDiffs(views)
		}
		return m.diffs
	}
	m.frame.points = m.frame.points[:0]
	m.UpdateGrid(reg)
	return m.ComputeDiffsFiltered(allow)
}

func (m *Manager) parallelDiffs(views []frameView) {
	var wg sync.WaitGroup
	count := min(4, runtime.GOMAXPROCS(0), len(views)/256)
	for i := 1; i < count; i++ {
		part := views[i*len(views)/count : (i+1)*len(views)/count]
		wg.Go(func() { m.diffViews(part, nil) })
	}
	m.diffViews(views[:len(views)/count], nil)
	wg.Wait()
}

func (m *Manager) diffViews(views []frameView, allow func(int64, int64) bool) {
	for i := range views {
		m.frameDiff(&views[i], allow)
	}
}

func (m *Manager) buildFrame(reg *registry.Registry) bool {
	f := &m.frame
	var ok bool
	f.snapshot, ok = reg.AppendInterestPositions(f.snapshot[:0])
	if !ok {
		m.allBuf = reg.AppendAll(m.allBuf[:0])
		defer func() { clear(m.allBuf); m.allBuf = m.allBuf[:0] }()
		if reg.SpacesInUse() {
			return false
		}
		for _, e := range m.allBuf {
			if e.IsGlobal() {
				return false
			}
			x, y := interestPosition(e)
			f.snapshot = append(f.snapshot, registry.InterestPoint{ID: e.EntityID(), X: float32(x), Y: float32(y)})
		}
	}
	n := len(f.snapshot)
	if len(f.points) == 0 || len(f.points)+n >= len(f.ids) || len(f.ids) > 8*n {
		f.reset(n)
	}
	f.tick++
	f.changed = f.changed[:0]

	f.pad = m.grid.cellSize / 8
	f.rows = slices.Grow(f.rows[:0], n)[:n]
	for row, e := range f.snapshot {
		id := e.ID
		loc := pos{float64(e.X), float64(e.Y)}
		i := f.rows[row]
		if i == 0 || f.points[i].id != id {
			slot := f.slot(id)
			i = f.ids[slot]
			if i == 0 {
				i = len(f.points)
				f.ids[slot] = i
				f.points = append(f.points, framePoint{id: id})
			}
			f.rows[row] = i
		}
		p := &f.points[i]
		if p.live == 0 || p.live+1 != f.tick || !(dist2(loc, p.ref) <= f.pad*f.pad) {
			if p.live != 0 && p.live+1 == f.tick {
				f.changed = append(f.changed, p.ref)
			}
			p.ref = loc
			f.changed = append(f.changed, loc)
		}
		p.pos, p.live = loc, f.tick
	}
	// Once enough references changed, refresh all lists together. Reset the
	// reference positions too so similar speeds share the next interval.
	if len(f.changed) > 12 {
		f.epoch++
		f.changed = f.changed[:0]
		for i := range f.points {
			f.points[i].ref = f.points[i].pos
		}
	}
	if len(f.views) == 0 {
		for sid, foi := range m.fois {
			scratch := m.diffScratch[sid]
			if scratch == nil {
				scratch = m.diffFor(sid)
			}
			f.views = append(f.views, frameView{sid: sid, foi: foi, known: m.known[sid], scratch: scratch})
		}
	}
	for i := range f.views {
		view := &f.views[i]
		foi := view.foi
		if view.anchor == 0 || view.anchor >= len(f.points) || f.points[view.anchor].id != foi.EntityID {
			view.anchor = f.ids[f.slot(foi.EntityID)]
		}
		p := &f.points[view.anchor]
		if p.live != f.tick || !(foi.Radius >= 0 && foi.Margin >= 0) || math.IsInf(foi.Radius+foi.Margin, 0) {
			return false
		}
	}
	m.indexFrame()
	return true
}

func (m *Manager) indexFrame() {
	f := &m.frame
	clear(f.cells)
	for i := 1; i < len(f.points); i++ {
		p := &f.points[i]
		if p.live != f.tick {
			if p.live != 0 && p.live+1 == f.tick {
				f.changed = append(f.changed, p.ref)
			}
			continue
		}
		p.cell = m.grid.toCell(p.ref.x, p.ref.y)
		bucket := f.bucket(p.cell)
		p.next, f.cells[bucket] = f.cells[bucket], i
	}
}

func (n *neighborhood) valid(f *frameGrid, foi *FOI, center pos, reach float64) bool {
	if n.epoch != f.epoch || n.foi != foi || !(dist2(n.center, center) <= f.pad*f.pad) {
		return false
	}
	for _, loc := range f.changed {
		if dist2(loc, n.center) <= reach*reach {
			return false
		}
	}
	return true
}

func (m *Manager) frameDiff(view *frameView, allow func(int64, int64) bool) {
	f := &m.frame
	sid, foi, scratch := view.sid, view.foi, view.scratch
	center := f.points[view.anchor].pos
	d := &scratch.diff
	previous, entries := d.Stayed, d.Entered
	d.Space = 0
	d.Entered = d.Entered[:0]
	d.Exited = d.Exited[:0]
	d.Stayed = d.Stayed[:0]
	n := &scratch.near
	known := view.known
	exit := foi.Radius + foi.Margin
	reach := math.Nextafter(exit+2*f.pad, math.Inf(1))
	if (allow != nil && n.stable > 0) || !n.valid(f, foi, center, reach) {
		inner := exit - 2*f.pad
		outer := math.Nextafter(foi.Radius+2*f.pad, math.Inf(1))
		n.epoch, n.foi, n.center = f.epoch, foi, center
		n.candidates = n.candidates[:0]
		// A missing anchor freezes previous members without listing them in
		// Stayed. Recover the complete set on return from that path.
		if len(previous)+len(entries) != len(known) {
			previous = previous[:0]
			entries = nil
			for id := range known {
				previous = append(previous, id)
			}
		}
		// Otherwise scan the compact lists before reusing their storage.
		for _, ids := range [2][]int64{previous, entries} {
			for _, id := range ids {
				p := &f.points[f.ids[f.slot(id)]]
				if p.live != f.tick || !(dist2(p.ref, center) <= reach*reach) {
					d.Exited = append(d.Exited, id)
					delete(known, id)
				}
			}
		}
		lo := m.grid.toCell(center.x-reach, center.y-reach)
		hi := m.grid.toCell(center.x+reach, center.y+reach)
		for cx := lo.cx; cx <= hi.cx; cx++ {
			for cy := lo.cy; cy <= hi.cy; cy++ {
				key := cellKey{cx, cy}
				for i := f.cells[f.bucket(key)]; i != 0; i = f.points[i].next {
					p := &f.points[i]
					if p.cell != key || !(dist2(p.ref, center) <= reach*reach) {
						continue
					}
					_, seen := known[p.id]
					refDist := dist2(p.ref, center)
					if seen && allow == nil && inner > 0 && refDist < inner*inner {
						d.Stayed = append(d.Stayed, p.id)
						continue
					}
					if !seen && refDist > outer*outer {
						continue
					}
					n.candidates = append(n.candidates, neighbor{i, seen})
				}
			}
		}
		n.stable = len(d.Stayed)
	} else {
		// A change of reference, removal, or policy invalidates this prefix
		// before either endpoint can cross its conservative distance bound.
		d.Stayed = d.Stayed[:n.stable]
	}
	enter2, exit2 := foi.Radius*foi.Radius, exit*exit
	for i := range n.candidates {
		c := &n.candidates[i]
		p := &f.points[c.index]
		distance := dist2(p.pos, center)
		if c.known {
			if p.live == f.tick && distance <= exit2 && (allow == nil || allow(sid, p.id)) {
				d.Stayed = append(d.Stayed, p.id)
			} else {
				c.known = false
				d.Exited = append(d.Exited, p.id)
				delete(known, p.id)
			}
		} else if p.live == f.tick && distance <= enter2 && (allow == nil || allow(sid, p.id)) {
			c.known = true
			known[p.id] = struct{}{}
			d.Entered = append(d.Entered, p.id)
		}
	}
}
