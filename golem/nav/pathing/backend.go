package navpathing

import (
	"fmt"

	"github.com/demiurgos-hub/golem-engine/golem/nav"
	"github.com/demiurgos-hub/golem-engine/golem/nav/internal/mapinput"
	"github.com/quasilyte/pathing"
)

// Backend wraps quasilyte/pathing's AStar to implement nav.Backend.
// It also implements nav.DynamicBackend: SetWalkable updates the grid at runtime.
//
// Create one with New, NewFromTiledLayer, or NewFromLDtkIntGrid, then pass it
// to Server.SetNavBackend.
type Backend struct {
	grid    *pathing.Grid
	astar   *pathing.AStar
	layer   pathing.GridLayer
	cols    int
	rows    int
	cellW   float64
	cellH   float64
	originX float64
	originY float64
}

// GridConfig is the parameter for New.
type GridConfig struct {
	// Cols and Rows are the grid dimensions in cells.
	Cols, Rows int
	// CellW and CellH are the cell size in world units. Must be positive
	// integer values (fractional parts are truncated by the underlying library).
	CellW, CellH float64
	// OriginX and OriginY are the world-space coordinates of the top-left
	// corner of the grid. For Tiled maps this is typically (0, 0). For LDtk,
	// use the level's WorldX and WorldY.
	OriginX, OriginY float64
	// Walkable reports whether the cell at (col, row) is passable.
	// col is in [0, Cols) and row is in [0, Rows).
	Walkable func(col, row int) bool
}

// New creates a Backend from a generic grid description.
func New(cfg GridConfig) (*Backend, error) {
	return newBackend(cfg.Cols, cfg.Rows, cfg.CellW, cfg.CellH, cfg.OriginX, cfg.OriginY, cfg.Walkable)
}

// NewFromTiledLayer builds a Backend directly from the raw fields of a parsed
// Tiled layer. Pass tiled.Map.Width, tiled.Map.Height, tiled.Map.TileWidth,
// tiled.Map.TileHeight, and tiled.Layer.Data (GID slice, row-major).
//
// blocked(gid) returns true for GIDs that are impassable. GID 0 (empty cell)
// is always treated as impassable regardless of blocked.
func NewFromTiledLayer(cols, rows, tileW, tileH int, data []int, blocked func(gid int) bool) (*Backend, error) {
	source := mapinput.RowMajor{Cols: cols, Values: data, Blocked: blocked}
	return newBackend(cols, rows, float64(tileW), float64(tileH), 0, 0, source.Walkable)
}

// NewFromLDtkIntGrid builds a Backend from an LDtk IntGrid layer. Pass
// ldtk.LayerInstance.CellsWide, CellsHigh, GridSize, the level's WorldX and
// WorldY as originX/Y, and ldtk.LayerInstance.IntGridCSV.
//
// blocked(val) returns true for IntGrid values that are impassable. Value 0
// (empty cell) is always treated as impassable.
func NewFromLDtkIntGrid(cols, rows, gridSize int, originX, originY float64, csv []int, blocked func(val int) bool) (*Backend, error) {
	source := mapinput.RowMajor{Cols: cols, Values: csv, Blocked: blocked}
	return newBackend(cols, rows, float64(gridSize), float64(gridSize), originX, originY, source.Walkable)
}

func newBackend(cols, rows int, cellW, cellH, originX, originY float64, walkable func(col, row int) bool) (*Backend, error) {
	if cols <= 0 || rows <= 0 {
		return nil, fmt.Errorf("nav/pathing: grid dimensions must be positive, got %dx%d", cols, rows)
	}
	if cellW <= 0 || cellH <= 0 {
		return nil, fmt.Errorf("nav/pathing: cell dimensions must be positive, got %gx%g", cellW, cellH)
	}

	g := pathing.NewGrid(pathing.GridConfig{
		WorldWidth:  uint(cols) * uint(cellW),
		WorldHeight: uint(rows) * uint(cellH),
		CellWidth:   uint(cellW),
		CellHeight:  uint(cellH),
	})

	// Mark impassable cells using the IsBlocked bit. All tile tags stay at 0.
	// The layer maps tag 0 → cost 1 (passable), and the blocked bit overrides
	// any cost to 0 (impassable) for flagged cells.
	for row := 0; row < rows; row++ {
		for col := 0; col < cols; col++ {
			if !walkable(col, row) {
				g.SetCellIsBlocked(pathing.GridCoord{X: col, Y: row}, true)
			}
		}
	}

	astar := pathing.NewAStar(pathing.AStarConfig{
		NumCols: uint(g.NumCols()),
		NumRows: uint(g.NumRows()),
	})

	// Tag 0 (default) → cost 1. The IsBlocked bit in the cell byte maps to
	// the second half of the GridLayer ([2]uint64), which is all zeros, giving
	// blocked cells a cost of 0 (impassable) regardless of their tile tag.
	layer := pathing.MakeGridLayer([8]uint8{0: 1})

	return &Backend{
		grid:    g,
		astar:   astar,
		layer:   layer,
		cols:    cols,
		rows:    rows,
		cellW:   cellW,
		cellH:   cellH,
		originX: originX,
		originY: originY,
	}, nil
}

// FindPath returns world-space waypoints from (x0,y0) to (x1,y1), including
// both the start position and the goal cell centre. Returns nil, false if
// either endpoint is out of bounds or a complete path cannot be constructed.
//
// Paths longer than 56 cells are handled transparently by chaining multiple
// BuildPath calls. The caller receives the complete path in one slice.
//
// Serialize calls on each backend because A* reuses its search state.
func (b *Backend) FindPath(x0, y0, x1, y1 float64) ([]nav.Point, bool) {
	start := b.worldToCell(x0, y0)
	goal := b.worldToCell(x1, y1)

	if !b.inBounds(start) || !b.inBounds(goal) {
		return nil, false
	}
	if start == goal {
		return []nav.Point{{X: x0, Y: y0}}, true
	}

	points := []nav.Point{{X: x0, Y: y0}}
	current := start

	for {
		result := b.buildSegment(current, goal)
		if result.Steps.Len() == 0 {
			return nil, false
		}

		// The pinned GridPath stores directions in reverse order. A 57th
		// push loses the first move, leaving the other 56 intact.
		repair := result.Steps.Len() == oversizedSegment && result.Steps.Peek() == pathing.DirNone
		if repair {
			if result.Partial || result.Finish != goal {
				return nil, false
			}
			result.Steps.Skip(1)
			first := result.Finish
			for tail := result.Steps; tail.HasNext(); {
				first = first.Move(tail.Next().Reversed())
			}
			if first.Dist(current) != 1 || b.grid.GetCellCost(first, b.layer) == 0 {
				return nil, false
			}
			current = first
			wx, wy := b.cellToWorld(current)
			points = append(points, nav.Point{X: wx, Y: wy})
		}

		for result.Steps.HasNext() {
			d := result.Steps.Next()
			if d == pathing.DirNone {
				return nil, false
			}
			current = current.Move(d)
			if repair && b.grid.GetCellCost(current, b.layer) == 0 {
				return nil, false
			}
			wx, wy := b.cellToWorld(current)
			points = append(points, nav.Point{X: wx, Y: wy})
		}

		if current != result.Finish || (!result.Partial && current != goal) {
			return nil, false
		}
		if !result.Partial {
			return points, true
		}
	}
}

// Remove the two 57-step workarounds once the pinned library includes
// https://github.com/quasilyte/pathing/pull/9. Keep the endpoint checks.
const oversizedSegment = 56 + 1

// At 57 steps due west or north the goal falls outside the pinned A*'s
// local parent map. Reconstruction can loop before BuildPath returns.
// Split off one step only when the entire straight route is walkable.
func (b *Backend) buildSegment(from, goal pathing.GridCoord) pathing.BuildPathResult {
	var dir pathing.Direction
	switch from.Sub(goal) {
	case pathing.GridCoord{X: oversizedSegment}:
		dir = pathing.DirLeft
	case pathing.GridCoord{Y: oversizedSegment}:
		dir = pathing.DirUp
	default:
		return b.astar.BuildPath(b.grid, from, goal, b.layer)
	}
	back := dir.Reversed()
	for c := goal; c != from; c = c.Move(back) {
		if b.grid.GetCellCost(c, b.layer) == 0 {
			return b.astar.BuildPath(b.grid, from, goal, b.layer)
		}
	}
	return pathing.BuildPathResult{
		Steps: pathing.MakeGridPath(dir), Finish: from.Move(dir), Partial: true,
	}
}

// SetWalkable marks the cell containing world-space coordinate (x, y) as
// passable (true) or impassable (false). Out-of-bounds coordinates are ignored.
//
// Not safe for concurrent use with FindPath. Callers must synchronise if
// SetWalkable is called from a different goroutine than FindPath.
func (b *Backend) SetWalkable(x, y float64, walkable bool) {
	coord := b.worldToCell(x, y)
	if b.inBounds(coord) {
		b.grid.SetCellIsBlocked(coord, !walkable)
	}
}

// worldToCell converts a world-space position to the grid cell that contains it.
// The origin offset is subtracted before delegating to the grid's PosToCoord,
// which performs integer division by cell size.
func (b *Backend) worldToCell(x, y float64) pathing.GridCoord {
	return b.grid.PosToCoord(x-b.originX, y-b.originY)
}

// cellToWorld returns the world-space centre of a grid cell, applying the
// origin offset to the grid's CoordToPos result.
func (b *Backend) cellToWorld(c pathing.GridCoord) (float64, float64) {
	cx, cy := b.grid.CoordToPos(c)
	return cx + b.originX, cy + b.originY
}

// inBounds reports whether a grid coordinate falls within the grid.
func (b *Backend) inBounds(c pathing.GridCoord) bool {
	return c.X >= 0 && c.X < b.cols && c.Y >= 0 && c.Y < b.rows
}
