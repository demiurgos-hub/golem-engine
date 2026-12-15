package interest

import (
	"math/rand"
	"slices"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func TestFrameMatchesGrid(t *testing.T) {
	for _, n := range []int{32, 520} {
		testFrameMatchesGrid(t, n)
	}
}
func testFrameMatchesGrid(t *testing.T, sessions int) {
	r := rand.New(rand.NewSource(42))
	reg := registry.NewRegistry()
	a, b := NewManager(5), NewManager(5)
	entities := make([]*testEntity, 200)
	for i := range entities {
		e := &testEntity{id: int64(i)*65536 + 1, x: r.NormFloat64() * 20, y: r.NormFloat64() * 20}
		entities[i] = e
		if err := reg.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	for i := range sessions {
		for _, m := range []*Manager{a, b} {
			m.AssignFOI(int64(i), entities[i%100].id, 10, 3)
		}
	}
	for tick := range 240 {
		for _, e := range entities {
			step := 1.0
			if tick >= 120 {
				step = 0.01
			}
			e.x += r.NormFloat64() * step
			e.y += r.NormFloat64() * step
		}
		entities[50].global = tick < 120 && tick%8 == 4
		if tick > 120 {
			entities[140].x = 0
			entities[140].y = 0
			if tick%4 == 0 {
				entities[140].x = 499
			}
		}
		if tick%7 == 0 {
			reg.DeleteEntity(entities[102].id)
		} else if tick%7 == 1 {
			if err := reg.Add(entities[102]); err != nil {
				t.Fatal(err)
			}
		}
		if tick%5 == 1 {
			for _, m := range []*Manager{a, b} {
				m.RemoveFOI(4)
				m.AssignFOI(4, entities[tick%100].id, 4, 0)
			}
		}
		var allow func(int64, int64) bool
		if tick%3 == 1 && tick < 160 {
			allow = func(s, id int64) bool { return (s+id)%7 != 0 }
		}
		got := a.UpdateDiffs(reg, allow)
		b.UpdateGrid(reg)
		want := b.ComputeDiffsFiltered(allow)
		if len(got) != len(want) {
			t.Fatalf("tick %d count", tick)
		}
		for sid, v := range want {
			d := got[sid]
			if d == nil || !slices.Equal(sortedIDs(d.Entered), sortedIDs(v.Entered)) || !slices.Equal(sortedIDs(d.Stayed), sortedIDs(v.Stayed)) || !slices.Equal(sortedIDs(d.Exited), sortedIDs(v.Exited)) {
				t.Fatalf("tick %d session %d got %+v want %+v", tick, sid, d, v)
			}
		}
	}
}

func BenchmarkFrameVisibility(b *testing.B) {
	entities := make([]*testEntity, 3200)
	reg := registry.NewRegistry()
	m := NewManager(16)
	r := rand.New(rand.NewSource(42))
	for i := range 3200 {
		e := &testEntity{id: int64(i + 1), x: r.Float64() * 640, y: r.Float64() * 640}
		if err := reg.Add(e); err != nil {
			b.Fatal(err)
		}
		entities[i] = e
		if i < 1000 {
			m.AssignFOI(e.id, e.id, 24, 4)
		}
	}
	for range 4 {
		m.UpdateDiffs(reg, nil)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j, e := range entities {
			e.x += 0.03
			if j < 1000 {
				e.y += 0.08
			}
		}
		for range 2 {
			p := entities[r.Intn(len(entities))]
			p.x = r.Float64() * 640
			p.y = r.Float64() * 640
		}
		m.UpdateDiffs(reg, nil)
	}
}
