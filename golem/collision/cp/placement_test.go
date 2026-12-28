package collisioncp

import (
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/jakecoffman/cp/v2"
)

func TestCrossingRetainsOnlyExistingOverlaps(t *testing.T) {
	for _, deferred := range []bool{true, false} {
		src, dst := New(), New()
		if !deferred {
			src.Space()
			dst.Space()
		}
		shape := collision.Circle{R: .5}
		src.Add(1, shape, 1, 2, false)
		dst.Add(2, shape, 2, 1, false)
		dst.Update(2, .75, 0)
		m := moveIDs(1)
		reject := func() {
			t.Helper()
			if _, err := src.PrepareTransfer(dst, m); err == nil {
				t.Fatal("allowed obstructed landing")
			}
		}
		reject()
		src.Add(2, shape, 2, 1, true)
		src.Update(2, .75, 0)
		reject()
		src.Set(2, shape, 2, 0, false)
		reject()
		src.Set(2, shape, 2, 1, false)
		m.SameEntity = func(int64) bool { return false }
		reject()
		m.SameEntity = nil
		stage := stageMove(t, src, dst, m)
		dst.Update(2, .5, 0)
		if stage.Validate() == nil {
			t.Fatal("missed deeper penetration")
		}
		dst.Update(2, .75, 0)
		m.Teleport = true
		reject()
		m.MaxPenetration = .25
		stageMove(t, src, dst, m)
		if deferred && (src.circles.disabled || dst.circles.disabled) {
			t.Fatal("preparation materialized deferred circles")
		}
	}
}

func TestRestingCrossingChecksOtherTerrain(t *testing.T) {
	src, dst := New(), New()
	for _, b := range []*CpBackend{src, dst} {
		b.Space().SetGravity(cp.Vector{Y: -10})
		b.space.AddShape(cp.NewSegment(b.space.StaticBody, cp.Vector{X: -10}, cp.Vector{X: 10}, 0))
	}
	src.AddDynamic(1, collision.AABB{W: 1, H: 1}, 1, 1, false, 1, 1, 0, .5)
	for range 40 {
		src.Step(.05)
	}
	if src.Body(1).Position().Y >= .5 {
		t.Fatal("expected resting penetration")
	}
	m := moveIDs(1)
	stage := stageMove(t, src, dst, m)
	wall := dst.space.AddShape(cp.NewSegment(dst.space.StaticBody, cp.Vector{X: .49}, cp.Vector{X: .49, Y: 2}, 0))
	if stage.Validate() == nil {
		t.Fatal("resting overlap excused a new wall")
	}
	dst.space.RemoveShape(wall)
	m.Teleport = true
	m.Members[0].Position = collision.Vec2(src.Body(1).Position())
	if _, err := src.PrepareTransfer(dst, m); err == nil {
		t.Fatal("teleport used resting penetration")
	}
	m.MaxPenetration = .05
	stageMove(t, src, dst, m)
}
