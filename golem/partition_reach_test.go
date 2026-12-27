package golem

import (
	"math"
	"math/rand"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/interest"
)

// Skipping an interior entity must never hide a crossing or a subscription.
func TestPartitionReachIsConservative(t *testing.T) {
	rng := rand.New(rand.NewSource(9))
	for layout := range 40 {
		c := PartitionConfig{Bounds: Bounds{Point{-300, -200}, Point{500, 400}}, WorkerFOI: float64(layout%4) * 20}
		for range 1 + rng.Intn(12) {
			c.Sites = append(c.Sites, Point{rng.Float64()*800 - 300, rng.Float64()*600 - 200})
		}
		part, err := newPartitioner(c)
		if err != nil {
			t.Fatal(err)
		}
		skipped := 0
		reach := make([]interest.Reach, len(part.regions))
		for i := range reach {
			reach[i] = part.reach(WorkerID(i))
		}
		for range 4000 {
			q := Point{rng.Float64()*840 - 320, rng.Float64()*640 - 220}
			owner, ok := part.Locate(q)
			for id := range part.regions {
				r := reach[id]
				if r.Within(q.X, q.Y) {
					continue
				}
				skipped++
				if !ok || owner != WorkerID(id) {
					t.Fatalf("layout %d skips %v owned by %d in region %d", layout, q, owner, id)
				}
				for peer := range part.regions {
					if peer != id && part.sees(WorkerID(peer), q) {
						t.Fatalf("layout %d hides %v from %d", layout, q, peer)
					}
				}
			}
		}
		if len(c.Sites) == 1 && skipped == 0 {
			t.Fatal("a lone region has no interior")
		}
		for id := range part.regions {
			r := reach[id]
			if !r.Within(math.NaN(), 0) || !r.Within(0, math.Inf(1)) {
				t.Fatal("invalid position skipped")
			}
		}
	}
}
