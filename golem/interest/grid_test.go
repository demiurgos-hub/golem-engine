package interest

import (
	"math/rand"
	"testing"
)

func TestGridMembershipLifecycle(t *testing.T) {
	g := NewGrid(2)
	expected := map[int64]pos{}
	rng := rand.New(rand.NewSource(42))
	for step := 0; step < 1000; step++ {
		id := int64(rng.Intn(20))
		p := pos{float64(rng.Intn(20)-10) / 2, float64(rng.Intn(20)-10) / 2}
		switch rng.Intn(3) {
		case 0:
			g.Insert(id, p.x, p.y)
			expected[id] = p
		case 1:
			g.Move(id, p.x, p.y)
			expected[id] = p
		case 2:
			g.Remove(id)
			delete(expected, id)
		}
		if len(g.idToSlot) != len(expected) || g.Len() != len(expected) {
			t.Fatalf("step %d: indexes disagree", step)
		}
		count := 0
		checkCell := func(key cellKey, cell []gridCellEntry) {
			for i, member := range cell {
				count++
				want, ok := expected[member.id]
				s := g.slots[member.slot]
				m := g.meta[member.slot]
				ck := cellKey{int(s.cx), int(s.cy)}
				if !ok || !m.alive || m.id != member.id || s.x != want.x || s.y != want.y || member.x != want.x || member.y != want.y || ck != key || s.cellIdx != int32(i) || key != g.toCell(want.x, want.y) {
					t.Fatalf("stale member %d", member.id)
				}
			}
		}
		for oy := 0; oy < g.denseH; oy++ {
			for ox := 0; ox < g.denseW; ox++ {
				if cell := g.denseCells[oy*g.denseW+ox]; len(cell) > 0 {
					checkCell(cellKey{g.denseMinX + ox, g.denseMinY + oy}, cell)
				}
			}
		}
		for k, cell := range g.overflow {
			if len(cell) == 0 {
				t.Fatal("empty overflow cell retained")
			}
			checkCell(cellKey{int(int32(k >> 32)), int(int32(k))}, cell)
		}
		if count != len(expected) {
			t.Fatal("membership count differs")
		}
	}
	for id := range expected {
		g.Remove(id)
	}
	if len(g.overflow) != 0 || len(g.idToSlot) != 0 || g.Len() != 0 {
		t.Fatal("removal did not prune indexes")
	}
	for _, cell := range g.denseCells {
		if len(cell) != 0 {
			t.Fatal("removal left dense cell entries")
		}
	}
}

func TestGridSameCellPositionAndNegativeBoundary(t *testing.T) {
	g := NewGrid(2)
	g.Insert(1, -.1, -.1)
	if slot := g.idToSlot[1]; (cellKey{int(g.slots[slot].cx), int(g.slots[slot].cy)}) != (cellKey{-1, -1}) {
		t.Fatal("negative coordinates must floor")
	}
	g.Move(1, -1.5, -1.5)
	if got := g.Query(-1.5, -1.5, 0); len(got) != 1 || got[0] != 1 {
		t.Fatalf("same-cell position not updated: %v", got)
	}
	if got := g.Query(-.1, -.1, 0); len(got) != 0 {
		t.Fatalf("stale position: %v", got)
	}
	g.Insert(1, 0, 0)
	if g.inDense(-1, -1) && len(g.denseCells[g.denseOffset(-1, -1)]) != 0 {
		t.Fatal("old cell retained")
	}
	if allocs := testing.AllocsPerRun(100, func() { g.Move(1, .5, .5) }); allocs != 0 {
		t.Fatalf("same-cell allocations=%g", allocs)
	}
}

func BenchmarkGridMove(b *testing.B) {
	for _, cross := range []bool{false, true} {
		name := "same-cell"
		if cross {
			name = "cross-cell"
		}
		b.Run(name, func(b *testing.B) {
			g := NewGrid(2)
			g.Insert(1, 0, 0)
			g.Insert(2, 2, 0)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				x := float64(i%2) * .5
				if cross {
					x *= 4
				}
				g.Move(1, x, 0)
			}
		})
	}
}
