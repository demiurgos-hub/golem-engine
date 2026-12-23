package avoidance

import (
	"fmt"
	"math"
	"testing"
)

func TestPassing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		p, v  Vec
		fixed bool
	}{
		{"opposing", Vec{3, 0}, Vec{-2, 0}, false}, {"fixed", Vec{}, Vec{}, true}, {"crossing", Vec{0, -3}, Vec{0, 2}, false}, {"overtaking", Vec{0, 0}, Vec{.65, 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := []Body{{ID: 1, Position: Vec{-3, 0}, Radius: .4}, {ID: 2, Position: tc.p, Radius: .55, Fixed: tc.fixed}}
			var s Solver
			for range 100 {
				s.Reset(b, 4, 8)
				v := s.Solve(0, Vec{2, 0}, 2, 6, .8, .05, nil)
				w := s.Solve(1, tc.v, 2, 6, .8, .05, nil)
				b[0].Velocity = v
				b[1].Velocity = w
				for i := range b {
					b[i].Position = b[i].Position.add(b[i].Velocity.mul(.05))
				}
				d := b[0].Position.sub(b[1].Position)
				if math.Sqrt(d.dot(d)) < .94 {
					t.Fatal("overlap", b)
				}
			}
			if b[0].Position.X < 4 {
				t.Fatal("stalled", b)
			}
		})
	}
}
func TestCoincidenceAndFilter(t *testing.T) {
	b := []Body{{ID: 7, Radius: 1}, {ID: 3, Radius: 1}}
	var s Solver
	s.Reset(b, 2, 1)
	v := s.Solve(0, Vec{}, 2, 4, 1, .05, nil)
	w := s.Solve(1, Vec{}, 2, 4, 1, .05, nil)
	if v.dot(w) >= 0 || v.dot(v) > 4 {
		t.Fatal(v, w)
	}
	if v := s.Solve(0, Vec{0, 5}, 2, 4, 1, .05, func(int) bool { return false }); v != (Vec{0, 2}) {
		t.Fatal(v)
	}
}
func group(n int) []Body {
	b := make([]Body, n)
	for i := range b {
		a := 2 * math.Pi * float64(i) / float64(n)
		b[i] = Body{ID: int64(i), Radius: .45, Position: Vec{math.Cos(a) * 2, math.Sin(a) * 2}}
	}
	return b
}
func TestCrowded(t *testing.T) {
	b := group(20)
	var s Solver
	s.Reset(b, 4, 8)
	if allocs := testing.AllocsPerRun(100, func() {
		s.Reset(b, 4, 8)
		for i, a := range b {
			v := s.Solve(i, a.Position.mul(-2), 3, 5, .8, .05, nil)
			if !(v.dot(v) <= 9.00001) {
				t.Fatal(v)
			}
		}
	}); allocs != 0 {
		t.Fatal(allocs)
	}
}
func BenchmarkGroups(b *testing.B) {
	for _, n := range []int{3, 6, 12, 20} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			crowd := group(n)
			var s Solver
			b.ReportAllocs()
			for b.Loop() {
				s.Reset(crowd, 4, 8)
				for i, a := range crowd {
					s.Solve(i, a.Position.mul(-1), 3, 5, .8, .05, nil)
				}
			}
		})
	}
}
