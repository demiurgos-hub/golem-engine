package collisioncp

import (
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	"testing"
)

func TestKinematicMotionAfterQueryOnlyUse(t *testing.T) {
	b := New()
	b.Add(42, collision.Circle{R: 1}, 1, 1, false)
	b.Update(42, 3, 7)
	if len(b.OverlapCircle(3, 7, 1, 1)) != 1 {
		t.Fatal("initial overlap missing")
	}
	b.SetVelocity(42, 20, 0)
	b.Step(0.5)
	if len(b.OverlapCircle(13, 7, 1, 1)) != 1 || len(b.OverlapCircle(3, 7, 1, 1)) != 0 {
		t.Fatal("overlap ignored simulated motion")
	}
}
