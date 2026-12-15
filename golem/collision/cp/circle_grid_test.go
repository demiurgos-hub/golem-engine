package collisioncp

import (
	"math/rand"
	"slices"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
)

func TestCircleGridAgainstNativeQueries(t *testing.T) {
	fast, reference := New(), New()
	reference.Space() // exposed spaces always use Chipmunk
	rng := rand.New(rand.NewSource(42))
	for id := int64(1); id <= 500; id++ {
		radius := rng.Float64() + 0.5
		x, y := rng.NormFloat64()*20, rng.NormFloat64()*20
		for _, b := range []*CpBackend{fast, reference} {
			b.Add(id, collision.Circle{R: radius}, 1<<(id%5), uint32(id%3), true)
			b.Update(id, x, y)
		}
	}
	for i := range 400 {
		id := rng.Int63n(500) + 1
		x, y := rng.NormFloat64()*20, rng.NormFloat64()*20
		for _, b := range []*CpBackend{fast, reference} {
			b.Update(id, x, y)
			if i%7 == 0 {
				b.Remove(id)
			}
			if i%23 == 1 {
				b.Set(id, collision.Circle{R: 2}, 1, 1, true)
			}
		}
		radius, mask := rng.Float64()*9, rng.Uint32()
		got, want := fast.OverlapCircle(x, y, radius, mask), reference.OverlapCircle(x, y, radius, mask)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("pass %d: %v vs %v", i, got, want)
		}
	}
	if fast.circles.disabled {
		t.Fatal("grid not active")
	}
	fast.Add(1000, collision.AABB{W: 1, H: 1}, 1, 1, true)
	if !fast.circles.disabled || !slices.Contains(fast.OverlapCircle(0, 0, 1, 1), 1000) {
		t.Fatal("mixed shape fallback")
	}
}
