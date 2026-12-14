package navpathing

import (
	"fmt"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/nav"
)

func TestFindPathSegmentBoundaries(t *testing.T) {
	for _, steps := range []int{55, 56, 57, 58, 112, 113, 114} {
		for _, dir := range []struct {
			name   string
			dx, dy int
		}{{"east", 1, 0}, {"south", 0, 1}, {"west", -1, 0}, {"north", 0, -1}} {
			t.Run(fmt.Sprintf("%s/%d", dir.name, steps), func(t *testing.T) {
				x, y := max(0, -steps*dir.dx), max(0, -steps*dir.dy)
				point := func(i int) nav.Point {
					return nav.Point{X: float64(2*(x+i*dir.dx) + 1), Y: float64(2*(y+i*dir.dy) + 1)}
				}
				start, goal := point(0), point(steps)
				cols, rows := steps+1, 1
				if dir.dy != 0 {
					cols, rows = rows, cols
				}
				b, err := New(GridConfig{
					Cols: cols, Rows: rows,
					CellW: 2, CellH: 2, Walkable: func(int, int) bool { return true },
				})
				if err != nil {
					t.Fatal(err)
				}
				path, ok := b.FindPath(start.X, start.Y, goal.X, goal.Y)
				if !ok || len(path) != steps+1 {
					t.Fatalf("got %d points, ok=%v, want %d", len(path), ok, steps+1)
				}
				for i, got := range path {
					if want := point(i); got != want {
						t.Fatalf("point %d = %v, want %v", i, got, want)
					}
				}
			})
		}
	}
}

func TestFindPathReverseBoundaryDetour(t *testing.T) {
	b, err := New(GridConfig{
		Cols: 58, Rows: 2, CellW: 2, CellH: 2,
		Walkable: func(x, y int) bool { return y == 1 || x == 0 || x == 57 },
	})
	if err != nil {
		t.Fatal(err)
	}
	path, ok := b.FindPath(115, 1, 1, 1)
	if !ok || len(path) != 60 || path[59] != (nav.Point{X: 1, Y: 1}) {
		t.Fatalf("unexpected detour %v, ok=%v", path, ok)
	}
	for i, got := range path[1:59] {
		if want := (nav.Point{X: float64(115 - 2*i), Y: 3}); got != want {
			t.Fatalf("point %d = %v, want %v", i+1, got, want)
		}
	}
	b.SetWalkable(1, 1, false)
	if path, ok := b.FindPath(115, 1, 1, 1); ok || path != nil {
		t.Fatalf("blocked destination returned %v, ok=%v", path, ok)
	}
}

func TestFindPathTurnAtSegmentBoundary(t *testing.T) {
	// Dropping the southward move would send the final 56 eastward moves through a wall.
	for _, turn := range []int{0, 56} {
		b, err := New(GridConfig{
			Cols: turn + 57, Rows: 2, CellW: 2, CellH: 2,
			Walkable: func(x, y int) bool {
				return (y == 0 && x <= turn) || (y == 1 && x >= turn)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		path, ok := b.FindPath(1, 1, float64(2*turn+113), 3)
		if !ok || len(path) != turn+58 {
			t.Fatalf("turn at %d: got %d points, ok=%v", turn, len(path), ok)
		}
		for i, got := range path {
			want := nav.Point{X: float64(2*i + 1), Y: 1}
			if i > turn {
				want.X -= 2
				want.Y = 3
			}
			if got != want {
				t.Fatalf("turn at %d: point %d = %v, want %v", turn, i, got, want)
			}
		}
	}
}

func TestPathChainingAndFractionalCellSize(t *testing.T) {
	b, err := New(GridConfig{Cols: 130, Rows: 1, CellW: 3.9, CellH: 3.9, Walkable: func(int, int) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	points, ok := b.FindPath(.25, .75, 388, 1)
	if !ok || len(points) != 130 {
		t.Fatalf("chained path len=%d ok=%v", len(points), ok)
	}
	if points[0] != (nav.Point{X: .25, Y: .75}) {
		t.Fatalf("start=%v", points[0])
	}
	for i := 1; i < len(points); i++ {
		if points[i] != (nav.Point{X: float64(i*3 + 1), Y: 1}) {
			t.Fatalf("point %d=%v", i, points[i])
		}
	}
}
