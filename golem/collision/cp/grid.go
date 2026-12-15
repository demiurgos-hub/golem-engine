package collisioncp

import (
	"math"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	"github.com/demiurgos-hub/golem-engine/golem/collision/internal/querygeom"
)

const cpMaxDenseSpan = 256

type cpCellKey struct {
	cx, cy int
}

func cpPackCellKey(cx, cy int) uint64 {
	return uint64(uint32(cx))<<32 | uint64(uint32(cy))
}

type cpGridEntry struct {
	id       int64
	x, y     float64
	r        float64
	hw, hh   float64
	layer    uint32
	mask     uint32
	slot     uint32
	isCircle bool
}

type cpGridSlot struct {
	ck      cpCellKey
	cellIdx int32
	alive   bool
}

// cpGrid is an internal center-cell spatial hash grid accelerating kinematic
// overlap and segment queries when the caller has not exposed cp.Space or
// added dynamic bodies.
type cpGrid struct {
	cellSize      float64
	invCellSize   float64
	maxHalfExtent float64

	slots     []cpGridSlot
	freeSlots []uint32
	count     int

	denseMinX  int
	denseMinY  int
	denseW     int
	denseH     int
	denseCells [][]cpGridEntry
	overflow   map[uint64][]cpGridEntry
}

func cpNextPow2Cell(v float64) float64 {
	c := 8.0
	for c < v && c < 1e9 {
		c *= 2
	}
	return c
}

func (g *cpGrid) ensureCellSize(halfExtent float64) {
	if halfExtent > g.maxHalfExtent {
		g.maxHalfExtent = halfExtent
	}
	if g.cellSize == 0 {
		g.cellSize = cpNextPow2Cell(16 * halfExtent)
		g.invCellSize = 1.0 / g.cellSize
	}
}

func (g *cpGrid) toCell(x, y float64) cpCellKey {
	return cpCellKey{
		cx: int(math.Floor(x * g.invCellSize)),
		cy: int(math.Floor(y * g.invCellSize)),
	}
}

func (g *cpGrid) inDense(cx, cy int) bool {
	return uint(cx-g.denseMinX) < uint(g.denseW) && uint(cy-g.denseMinY) < uint(g.denseH)
}

func (g *cpGrid) denseOffset(cx, cy int) int {
	return (cy-g.denseMinY)*g.denseW + (cx - g.denseMinX)
}

func (g *cpGrid) ensureDense(ck cpCellKey) bool {
	if g.denseW == 0 {
		g.denseMinX = ck.cx - 8
		g.denseMinY = ck.cy - 8
		g.denseW = 16
		g.denseH = 16
		g.denseCells = make([][]cpGridEntry, 16*16)
		return true
	}
	if g.inDense(ck.cx, ck.cy) {
		return true
	}
	minX := min(g.denseMinX, ck.cx)
	maxX := max(g.denseMinX+g.denseW-1, ck.cx)
	minY := min(g.denseMinY, ck.cy)
	maxY := max(g.denseMinY+g.denseH-1, ck.cy)
	spanX := maxX - minX + 1
	spanY := maxY - minY + 1
	if spanX > cpMaxDenseSpan || spanY > cpMaxDenseSpan {
		return false
	}
	newW := g.denseW
	for newW < spanX {
		newW <<= 1
	}
	if newW > cpMaxDenseSpan {
		newW = cpMaxDenseSpan
	}
	newH := g.denseH
	for newH < spanY {
		newH <<= 1
	}
	if newH > cpMaxDenseSpan {
		newH = cpMaxDenseSpan
	}
	newMinX := minX - (newW-spanX)/2
	newMinY := minY - (newH-spanY)/2

	newCells := make([][]cpGridEntry, newW*newH)
	for oy := 0; oy < g.denseH; oy++ {
		srcRow := g.denseCells[oy*g.denseW : (oy+1)*g.denseW]
		dstOff := (g.denseMinY+oy-newMinY)*newW + (g.denseMinX - newMinX)
		copy(newCells[dstOff:dstOff+g.denseW], srcRow)
	}
	g.denseMinX = newMinX
	g.denseMinY = newMinY
	g.denseW = newW
	g.denseH = newH
	g.denseCells = newCells

	if len(g.overflow) > 0 {
		for k, entries := range g.overflow {
			cx := int(int32(k >> 32))
			cy := int(int32(k))
			if g.inDense(cx, cy) {
				g.denseCells[g.denseOffset(cx, cy)] = entries
				delete(g.overflow, k)
			}
		}
	}
	return true
}

func (g *cpGrid) addToCell(e cpGridEntry, ck cpCellKey) int32 {
	if g.ensureDense(ck) {
		off := g.denseOffset(ck.cx, ck.cy)
		cell := g.denseCells[off]
		idx := int32(len(cell))
		g.denseCells[off] = append(cell, e)
		return idx
	}
	if g.overflow == nil {
		g.overflow = make(map[uint64][]cpGridEntry)
	}
	k := cpPackCellKey(ck.cx, ck.cy)
	cell := g.overflow[k]
	idx := int32(len(cell))
	g.overflow[k] = append(cell, e)
	return idx
}

func (g *cpGrid) removeFromCell(ck cpCellKey, cellIdx int32) {
	if g.inDense(ck.cx, ck.cy) {
		off := g.denseOffset(ck.cx, ck.cy)
		cell := g.denseCells[off]
		last := len(cell) - 1
		if int(cellIdx) != last {
			moved := cell[last]
			cell[cellIdx] = moved
			g.slots[moved.slot].cellIdx = cellIdx
		}
		g.denseCells[off] = cell[:last]
		return
	}
	k := cpPackCellKey(ck.cx, ck.cy)
	cell := g.overflow[k]
	last := len(cell) - 1
	if int(cellIdx) != last {
		moved := cell[last]
		cell[cellIdx] = moved
		g.slots[moved.slot].cellIdx = cellIdx
	}
	cell = cell[:last]
	if len(cell) == 0 {
		delete(g.overflow, k)
	} else {
		g.overflow[k] = cell
	}
}

func (g *cpGrid) insert(e cpGridEntry) uint32 {
	he := e.r
	if !e.isCircle {
		he = max(e.hw, e.hh)
	}
	g.ensureCellSize(he)
	var slot uint32
	if n := len(g.freeSlots); n > 0 {
		slot = g.freeSlots[n-1]
		g.freeSlots = g.freeSlots[:n-1]
	} else {
		slot = uint32(len(g.slots))
		g.slots = append(g.slots, cpGridSlot{})
	}
	e.slot = slot
	ck := g.toCell(e.x, e.y)
	idx := g.addToCell(e, ck)
	g.slots[slot] = cpGridSlot{ck: ck, cellIdx: idx, alive: true}
	g.count++
	return slot
}

func (g *cpGrid) remove(slot uint32) {
	s := &g.slots[slot]
	if !s.alive {
		return
	}
	g.removeFromCell(s.ck, s.cellIdx)
	s.alive = false
	s.cellIdx = -1
	g.freeSlots = append(g.freeSlots, slot)
	g.count--
}

func (g *cpGrid) move(slot uint32, x, y float64) {
	s := &g.slots[slot]
	newCK := g.toCell(x, y)
	if s.ck == newCK {
		if g.inDense(s.ck.cx, s.ck.cy) {
			e := &g.denseCells[g.denseOffset(s.ck.cx, s.ck.cy)][s.cellIdx]
			e.x = x
			e.y = y
			return
		}
		e := &g.overflow[cpPackCellKey(s.ck.cx, s.ck.cy)][s.cellIdx]
		e.x = x
		e.y = y
		return
	}
	var entry cpGridEntry
	if g.inDense(s.ck.cx, s.ck.cy) {
		entry = g.denseCells[g.denseOffset(s.ck.cx, s.ck.cy)][s.cellIdx]
	} else {
		entry = g.overflow[cpPackCellKey(s.ck.cx, s.ck.cy)][s.cellIdx]
	}
	g.removeFromCell(s.ck, s.cellIdx)
	entry.x = x
	entry.y = y
	s.cellIdx = g.addToCell(entry, newCK)
	s.ck = newCK
}

func (g *cpGrid) overlapCircle(cx, cy, radius float64, layerMask uint32) []int64 {
	if g.count == 0 || layerMask == 0 {
		return nil
	}
	reach := radius + g.maxHalfExtent
	minCX := int(math.Floor((cx - reach) * g.invCellSize))
	maxCX := int(math.Floor((cx + reach) * g.invCellSize))
	minCY := int(math.Floor((cy - reach) * g.invCellSize))
	maxCY := int(math.Floor((cy + reach) * g.invCellSize))

	var stack [64]int64
	n := 0
	var spill []int64
	r2 := radius * radius

	if len(g.overflow) == 0 {
		if g.denseW == 0 {
			return nil
		}
		dMinX, dMaxX := g.denseMinX, g.denseMinX+g.denseW-1
		dMinY, dMaxY := g.denseMinY, g.denseMinY+g.denseH-1
		if minCX < dMinX {
			minCX = dMinX
		}
		if maxCX > dMaxX {
			maxCX = dMaxX
		}
		if minCY < dMinY {
			minCY = dMinY
		}
		if maxCY > dMaxY {
			maxCY = dMaxY
		}
		if minCX > maxCX || minCY > maxCY {
			return nil
		}
		w := g.denseW
		cells := g.denseCells
		for gy := minCY; gy <= maxCY; gy++ {
			row := cells[(gy-dMinY)*w:]
			for gx := minCX; gx <= maxCX; gx++ {
				entries := row[gx-dMinX]
				for i := range entries {
					e := &entries[i]
					if e.mask == 0 || (e.layer&layerMask) == 0 {
						continue
					}
					var hit bool
					if e.isCircle {
						dx := cx - e.x
						dy := cy - e.y
						total := radius + e.r
						hit = dx*dx+dy*dy < total*total
					} else {
						qx := math.Max(e.x-e.hw, math.Min(cx, e.x+e.hw))
						qy := math.Max(e.y-e.hh, math.Min(cy, e.y+e.hh))
						dx := cx - qx
						dy := cy - qy
						hit = dx*dx+dy*dy < r2
					}
					if hit {
						if spill != nil {
							spill = append(spill, e.id)
						} else if n < len(stack) {
							stack[n] = e.id
							n++
						} else {
							spill = make([]int64, len(stack)+1, len(stack)*2)
							copy(spill, stack[:])
							spill[len(stack)] = e.id
						}
					}
				}
			}
		}
	} else {
		for gy := minCY; gy <= maxCY; gy++ {
			for gx := minCX; gx <= maxCX; gx++ {
				var entries []cpGridEntry
				if g.inDense(gx, gy) {
					entries = g.denseCells[g.denseOffset(gx, gy)]
				} else {
					entries = g.overflow[cpPackCellKey(gx, gy)]
				}
				for i := range entries {
					e := &entries[i]
					if e.mask == 0 || (e.layer&layerMask) == 0 {
						continue
					}
					var hit bool
					if e.isCircle {
						dx := cx - e.x
						dy := cy - e.y
						total := radius + e.r
						hit = dx*dx+dy*dy < total*total
					} else {
						qx := math.Max(e.x-e.hw, math.Min(cx, e.x+e.hw))
						qy := math.Max(e.y-e.hh, math.Min(cy, e.y+e.hh))
						dx := cx - qx
						dy := cy - qy
						hit = dx*dx+dy*dy < r2
					}
					if hit {
						if spill != nil {
							spill = append(spill, e.id)
						} else if n < len(stack) {
							stack[n] = e.id
							n++
						} else {
							spill = make([]int64, len(stack)+1, len(stack)*2)
							copy(spill, stack[:])
							spill[len(stack)] = e.id
						}
					}
				}
			}
		}
	}

	if spill != nil {
		return spill
	}
	if n == 0 {
		return nil
	}
	out := make([]int64, n)
	copy(out, stack[:n])
	return out
}

func (g *cpGrid) overlapBox(cx, cy, hw, hh float64, layerMask uint32) []int64 {
	if g.count == 0 || layerMask == 0 {
		return nil
	}
	reachX := hw + g.maxHalfExtent
	reachY := hh + g.maxHalfExtent
	minCX := int(math.Floor((cx - reachX) * g.invCellSize))
	maxCX := int(math.Floor((cx + reachX) * g.invCellSize))
	minCY := int(math.Floor((cy - reachY) * g.invCellSize))
	maxCY := int(math.Floor((cy + reachY) * g.invCellSize))

	var stack [64]int64
	n := 0
	var spill []int64

	visit := func(entries []cpGridEntry) {
		for i := range entries {
			e := &entries[i]
			if e.mask == 0 || (e.layer&layerMask) == 0 {
				continue
			}
			var hit bool
			if e.isCircle {
				qx := math.Max(cx-hw, math.Min(e.x, cx+hw))
				qy := math.Max(cy-hh, math.Min(e.y, cy+hh))
				dx := e.x - qx
				dy := e.y - qy
				hit = dx*dx+dy*dy < e.r*e.r
			} else {
				hit = math.Abs(cx-e.x) < hw+e.hw && math.Abs(cy-e.y) < hh+e.hh
			}
			if hit {
				if spill != nil {
					spill = append(spill, e.id)
				} else if n < len(stack) {
					stack[n] = e.id
					n++
				} else {
					spill = make([]int64, len(stack)+1, len(stack)*2)
					copy(spill, stack[:])
					spill[len(stack)] = e.id
				}
			}
		}
	}

	if len(g.overflow) == 0 {
		if g.denseW == 0 {
			return nil
		}
		dMinX, dMaxX := g.denseMinX, g.denseMinX+g.denseW-1
		dMinY, dMaxY := g.denseMinY, g.denseMinY+g.denseH-1
		if minCX < dMinX {
			minCX = dMinX
		}
		if maxCX > dMaxX {
			maxCX = dMaxX
		}
		if minCY < dMinY {
			minCY = dMinY
		}
		if maxCY > dMaxY {
			maxCY = dMaxY
		}
		for gy := minCY; gy <= maxCY; gy++ {
			row := g.denseCells[(gy-dMinY)*g.denseW:]
			for gx := minCX; gx <= maxCX; gx++ {
				visit(row[gx-dMinX])
			}
		}
	} else {
		for gy := minCY; gy <= maxCY; gy++ {
			for gx := minCX; gx <= maxCX; gx++ {
				if g.inDense(gx, gy) {
					visit(g.denseCells[g.denseOffset(gx, gy)])
				} else {
					visit(g.overflow[cpPackCellKey(gx, gy)])
				}
			}
		}
	}

	if spill != nil {
		return spill
	}
	if n == 0 {
		return nil
	}
	out := make([]int64, n)
	copy(out, stack[:n])
	return out
}

func (g *cpGrid) castSegment(px, py, qx, qy, qhw, qhh float64, layerMask uint32, collectAll bool) []collision.RaycastHit {
	if g.count == 0 || layerMask == 0 {
		return nil
	}
	dx, dy := qx-px, qy-py
	minX := math.Min(px, qx)
	maxX := math.Max(px, qx)
	minY := math.Min(py, qy)
	maxY := math.Max(py, qy)
	pad := math.Abs(qhw)
	if qhh > 0 {
		pad = math.Max(pad, qhh)
	}
	pad += g.maxHalfExtent
	minCX := int(math.Floor((minX - pad) * g.invCellSize))
	maxCX := int(math.Floor((maxX + pad) * g.invCellSize))
	minCY := int(math.Floor((minY - pad) * g.invCellSize))
	maxCY := int(math.Floor((maxY + pad) * g.invCellSize))

	var hits []collision.RaycastHit
	visit := func(entries []cpGridEntry) {
		for i := range entries {
			e := &entries[i]
			if e.mask == 0 || (e.layer&layerMask) == 0 {
				continue
			}
			var prim querygeom.Primitive
			if e.isCircle {
				prim = querygeom.Circle(e.r)
			} else {
				prim = querygeom.Box(e.hw, e.hh)
			}
			t, n, hit := querygeom.CastSegment(px, py, qx, qy, qhw, qhh, e.x, e.y, prim)
			if !hit {
				continue
			}
			hits = append(hits, collision.RaycastHit{
				EntityID: e.id,
				Point:    collision.Vec2{X: px + t*dx, Y: py + t*dy},
				Normal:   n,
				Fraction: t,
			})
		}
	}

	if len(g.overflow) == 0 {
		if g.denseW == 0 {
			return nil
		}
		dMinX, dMaxX := g.denseMinX, g.denseMinX+g.denseW-1
		dMinY, dMaxY := g.denseMinY, g.denseMinY+g.denseH-1
		if minCX < dMinX {
			minCX = dMinX
		}
		if maxCX > dMaxX {
			maxCX = dMaxX
		}
		if minCY < dMinY {
			minCY = dMinY
		}
		if maxCY > dMaxY {
			maxCY = dMaxY
		}
		for gy := minCY; gy <= maxCY; gy++ {
			row := g.denseCells[(gy-dMinY)*g.denseW:]
			for gx := minCX; gx <= maxCX; gx++ {
				visit(row[gx-dMinX])
			}
		}
	} else {
		for gy := minCY; gy <= maxCY; gy++ {
			for gx := minCX; gx <= maxCX; gx++ {
				if g.inDense(gx, gy) {
					visit(g.denseCells[g.denseOffset(gx, gy)])
				} else {
					visit(g.overflow[cpPackCellKey(gx, gy)])
				}
			}
		}
	}
	if len(hits) == 0 {
		return nil
	}
	collision.SortHits(hits)
	if !collectAll && len(hits) > 0 {
		return hits[:1]
	}
	return hits
}
