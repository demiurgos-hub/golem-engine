package interest

import "github.com/demiurgos-hub/golem-engine/golem/registry"

type cellKey struct {
	cx, cy int
}

type pos struct {
	x, y float64
}

func packCellKey(cx, cy int) uint64 {
	return uint64(uint32(cx))<<32 | uint64(uint32(cy))
}

const maxDenseSpan = 256

// gridCellEntry stores an entity's grid slot and manager slot (8 bytes) so
// same-cell position updates never touch cell slices and dense cells stay tiny.
type gridCellEntry struct {
	slot  uint32 // index into Grid.slots and Grid.meta
	mSlot uint32 // manager entity slot (0 when Grid is used standalone)
}

type gridSlot struct {
	x, y     float64 // 16 bytes
	cx, cy   int32   //  8 bytes
	denseOff int32   //  4 bytes: cached offset into denseCells, or -1 if in overflow
	cellIdx  int32   //  4 bytes
}

type gridSlotMeta struct {
	source    registry.Entity
	id        int64
	mSlot     uint32
	spatial3D bool
	alive     bool
}

func fastFloor(v float64) int {
	i := int(v)
	if v < float64(i) {
		return i - 1
	}
	return i
}

// Grid is a spatial hash grid that allows efficient spatial queries.
// Not thread-safe; designed to be used exclusively from the game tick goroutine.
type Grid struct {
	cellSize    float64
	invCellSize float64

	idToSlot  map[int64]uint32
	slots     []gridSlot
	meta      []gridSlotMeta
	freeSlots []uint32
	count     int

	// Bounded flat 2D dense grid for cache-friendly O(1) cell access without hashing.
	denseMinX  int
	denseMinY  int
	denseW     int
	denseH     int
	denseCells [][]gridCellEntry

	// Fallback sparse map for cells outside the dense 2D window.
	overflow map[uint64][]gridCellEntry
}

// NewGrid creates a spatial hash grid with the given cell size.
func NewGrid(cellSize float64) *Grid {
	return &Grid{
		cellSize:    cellSize,
		invCellSize: 1.0 / cellSize,
		idToSlot:    make(map[int64]uint32),
	}
}

func (g *Grid) toCell(x, y float64) cellKey {
	return cellKey{
		cx: fastFloor(x * g.invCellSize),
		cy: fastFloor(y * g.invCellSize),
	}
}

// Len returns the number of entities currently stored in the grid.
func (g *Grid) Len() int {
	return g.count
}

func (g *Grid) inDense(cx, cy int) bool {
	return uint(cx-g.denseMinX) < uint(g.denseW) && uint(cy-g.denseMinY) < uint(g.denseH)
}

func (g *Grid) denseOffset(cx, cy int) int {
	return (cy-g.denseMinY)*g.denseW + (cx - g.denseMinX)
}

// ensureDense tries to include ck inside the flat 2D dense window if doing so
// stays within maxDenseSpan in both dimensions.
func (g *Grid) ensureDense(ck cellKey) bool {
	if g.denseW == 0 {
		g.denseMinX = ck.cx - 8
		g.denseMinY = ck.cy - 8
		g.denseW = 16
		g.denseH = 16
		g.denseCells = make([][]gridCellEntry, 16*16)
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
	if spanX > maxDenseSpan || spanY > maxDenseSpan {
		return false
	}

	newW := g.denseW
	for newW < spanX {
		newW <<= 1
	}
	if newW > maxDenseSpan {
		newW = maxDenseSpan
	}
	newH := g.denseH
	for newH < spanY {
		newH <<= 1
	}
	if newH > maxDenseSpan {
		newH = maxDenseSpan
	}

	// Center extra padding around the required span.
	newMinX := minX - (newW-spanX)/2
	newMinY := minY - (newH-spanY)/2

	newCells := make([][]gridCellEntry, newW*newH)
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

	// Promote any overflow entries that now fall inside the grown dense window.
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
	// Refresh cached denseOff on all live slots after denseCells layout change.
	for i := range g.slots {
		if !g.meta[i].alive {
			continue
		}
		s := &g.slots[i]
		cx, cy := int(s.cx), int(s.cy)
		if g.inDense(cx, cy) {
			s.denseOff = int32(g.denseOffset(cx, cy))
		} else {
			s.denseOff = -1
		}
	}
	return true
}

func (g *Grid) addEntryToCell(e gridCellEntry, ck cellKey) (cellIdx int32, denseOff int32) {
	if g.ensureDense(ck) {
		off := g.denseOffset(ck.cx, ck.cy)
		cell := g.denseCells[off]
		idx := int32(len(cell))
		g.denseCells[off] = append(cell, e)
		return idx, int32(off)
	}
	if g.overflow == nil {
		g.overflow = make(map[uint64][]gridCellEntry)
	}
	k := packCellKey(ck.cx, ck.cy)
	cell := g.overflow[k]
	idx := int32(len(cell))
	g.overflow[k] = append(cell, e)
	return idx, -1
}

func (g *Grid) removeEntryFromCell(slot uint32, ck cellKey, denseOff, cellIdx int32) {
	if denseOff >= 0 {
		cell := g.denseCells[denseOff]
		last := len(cell) - 1
		if int(cellIdx) != last {
			moved := cell[last]
			cell[cellIdx] = moved
			g.slots[moved.slot].cellIdx = cellIdx
		}
		g.denseCells[denseOff] = cell[:last]
		return
	}
	k := packCellKey(ck.cx, ck.cy)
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

// Insert adds an entity at the given position. If the entity already exists
// it is moved instead.
func (g *Grid) Insert(id int64, x, y float64) {
	g.insertWithMSlot(id, x, y, 0)
}

func (g *Grid) insertWithMSlot(id int64, x, y float64, mSlot uint32) uint32 {
	if slot, exists := g.idToSlot[id]; exists {
		g.meta[slot].mSlot = mSlot
		s := &g.slots[slot]
		if s.denseOff >= 0 {
			g.denseCells[s.denseOff][s.cellIdx].mSlot = mSlot
		} else {
			g.overflow[packCellKey(int(s.cx), int(s.cy))][s.cellIdx].mSlot = mSlot
		}
		g.moveSlot(slot, x, y)
		return slot
	}
	var slot uint32
	if n := len(g.freeSlots); n > 0 {
		slot = g.freeSlots[n-1]
		g.freeSlots = g.freeSlots[:n-1]
	} else {
		slot = uint32(len(g.slots))
		g.slots = append(g.slots, gridSlot{})
		g.meta = append(g.meta, gridSlotMeta{})
	}
	ck := g.toCell(x, y)
	cellIdx, denseOff := g.addEntryToCell(gridCellEntry{slot: slot, mSlot: mSlot}, ck)
	g.slots[slot] = gridSlot{
		x:        x,
		y:        y,
		cx:       int32(ck.cx),
		cy:       int32(ck.cy),
		denseOff: denseOff,
		cellIdx:  cellIdx,
	}
	g.meta[slot] = gridSlotMeta{
		id:    id,
		mSlot: mSlot,
		alive: true,
	}
	g.idToSlot[id] = slot
	g.count++
	return slot
}

// Remove deletes an entity from the grid.
func (g *Grid) Remove(id int64) {
	slot, ok := g.idToSlot[id]
	if !ok {
		return
	}
	g.removeSlot(slot)
}

func (g *Grid) removeSlot(slot uint32) {
	m := &g.meta[slot]
	if !m.alive {
		return
	}
	s := &g.slots[slot]
	g.removeEntryFromCell(slot, cellKey{cx: int(s.cx), cy: int(s.cy)}, s.denseOff, s.cellIdx)
	delete(g.idToSlot, m.id)
	m.alive = false
	m.source = nil
	s.denseOff = -1
	s.cellIdx = -1
	g.freeSlots = append(g.freeSlots, slot)
	g.count--
}

// Move updates an entity's position. Only rehashes when the entity crosses
// a cell boundary.
func (g *Grid) Move(id int64, x, y float64) {
	slot, ok := g.idToSlot[id]
	if !ok {
		g.Insert(id, x, y)
		return
	}
	g.moveSlot(slot, x, y)
}

func (g *Grid) moveSlot(slot uint32, x, y float64) {
	s := &g.slots[slot]
	s.x = x
	s.y = y
	newCX := int32(fastFloor(x * g.invCellSize))
	newCY := int32(fastFloor(y * g.invCellSize))
	if s.cx == newCX && s.cy == newCY {
		return
	}
	g.moveSlotCrossCell(slot, int(newCX), int(newCY))
}

func (g *Grid) moveSlotCrossCell(slot uint32, newCX, newCY int) {
	s := &g.slots[slot]
	g.removeEntryFromCell(slot, cellKey{cx: int(s.cx), cy: int(s.cy)}, s.denseOff, s.cellIdx)
	m := &g.meta[slot]
	s.cellIdx, s.denseOff = g.addEntryToCell(gridCellEntry{slot: slot, mSlot: m.mSlot}, cellKey{cx: newCX, cy: newCY})
	s.cx = int32(newCX)
	s.cy = int32(newCY)
}

// Position returns the stored position of an entity and whether the grid
// tracks it.
func (g *Grid) Position(id int64) (x, y float64, ok bool) {
	slot, ok := g.idToSlot[id]
	if !ok {
		return 0, 0, false
	}
	s := &g.slots[slot]
	return s.x, s.y, true
}

// Has reports whether an entity is tracked by the grid.
func (g *Grid) Has(id int64) bool {
	_, ok := g.idToSlot[id]
	return ok
}

// Query returns all entity IDs whose position is within radius of (cx, cy).
// Uses a bounding-box cell scan followed by a squared-distance check.
func (g *Grid) Query(cx, cy, radius float64) []int64 {
	return g.QueryInto(cx, cy, radius, nil)
}

// QueryInto appends all entity IDs within radius of (cx, cy) into dst and
// returns the resulting slice. Callers may pass a reused buffer to avoid
// per-query allocations.
func (g *Grid) QueryInto(cx, cy, radius float64, dst []int64) []int64 {
	result := dst[:0]
	if g.count == 0 {
		return result
	}
	r2 := radius * radius
	minCX := fastFloor((cx - radius) * g.invCellSize)
	maxCX := fastFloor((cx + radius) * g.invCellSize)
	minCY := fastFloor((cy - radius) * g.invCellSize)
	maxCY := fastFloor((cy + radius) * g.invCellSize)

	if len(g.overflow) == 0 {
		if g.denseW == 0 {
			return result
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
			return result
		}
		w := g.denseW
		cells := g.denseCells
		slots := g.slots
		meta := g.meta
		for gy := minCY; gy <= maxCY; gy++ {
			row := cells[(gy-dMinY)*w:]
			for gx := minCX; gx <= maxCX; gx++ {
				entries := row[gx-dMinX]
				for _, e := range entries {
					gs := &slots[e.slot]
					dx := gs.x - cx
					dy := gs.y - cy
					if dx*dx+dy*dy <= r2 {
						result = append(result, meta[e.slot].id)
					}
				}
			}
		}
		return result
	}

	slots := g.slots
	meta := g.meta
	for gy := minCY; gy <= maxCY; gy++ {
		for gx := minCX; gx <= maxCX; gx++ {
			var entries []gridCellEntry
			if g.inDense(gx, gy) {
				entries = g.denseCells[g.denseOffset(gx, gy)]
			} else {
				entries = g.overflow[packCellKey(gx, gy)]
			}
			for _, e := range entries {
				gs := &slots[e.slot]
				dx := gs.x - cx
				dy := gs.y - cy
				if dx*dx+dy*dy <= r2 {
					result = append(result, meta[e.slot].id)
				}
			}
		}
	}
	return result
}
