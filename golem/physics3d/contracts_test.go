package physics3d

import (
	"errors"
	"fmt"
	"math"
	"testing"
)

func TestNativeSolverConfigDefaultsAndBounds(t *testing.T) {
	c := DefaultConfig()
	if err := c.Validate(); err != nil || c.Substeps != 4 || c.TickRate != 20 || c.SolverVelocityIterations != 1 || c.SolverRelaxIterations != 1 {
		t.Fatalf("native defaults: %+v error=%v", c, err)
	}
	for _, invalid := range []int{0, 17} {
		c = DefaultConfig()
		c.SolverVelocityIterations = invalid
		if c.Validate() == nil {
			t.Fatalf("velocity pass count %d accepted", invalid)
		}
		c = DefaultConfig()
		c.SolverRelaxIterations = invalid
		if c.Validate() == nil {
			t.Fatalf("relaxation pass count %d accepted", invalid)
		}
	}
}

func TestQueryValidationAndEnvelope(t *testing.T) {
	q := Query{Kind: Ray, Pose: Identity()}
	if q.Validate() != nil {
		t.Fatal("stationary ray rejected")
	}
	q.Pose.Position.X = CoordinateLimit
	q.Translation.X = 1
	if q.Validate() == nil {
		t.Fatal("out of envelope accepted")
	}
	q.Translation.X = 0
	q.Pose.Position.Y = float32(math.NaN())
	if q.Validate() == nil {
		t.Fatal("NaN accepted")
	}
}
func TestShapeValidation(t *testing.T) {
	for _, s := range []ShapeDesc{{Kind: Sphere}, {Kind: Box, HalfExtents: Vec3{1, -1, 1}}, {Kind: TriangleMesh, Vertices: []Vec3{{}, {X: 1}, {X: 2}}, Indices: []uint32{0, 1, 2}}} {
		if s.Validate() == nil {
			t.Fatalf("invalid geometry accepted: %+v", s)
		}
	}
}

func TestHullVertexLimitValidation(t *testing.T) {
	hull := ShapeDesc{Kind: Convex, Vertices: []Vec3{{}, {X: 1}, {Y: 1}, {Z: 1}}, HullVertexLimit: 255}
	if err := hull.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []ShapeDesc{
		{Kind: Box, HalfExtents: Vec3{1, 1, 1}, HullVertexLimit: 255},
		{Kind: Convex, Vertices: hull.Vertices, HullVertexLimit: MinHullVertexLimit - 1},
		{Kind: Convex, Vertices: hull.Vertices, HullVertexLimit: MaxHullVertexLimit + 1},
	} {
		if s.Validate() == nil {
			t.Fatalf("invalid hull vertex limit accepted: %+v", s)
		}
	}
}

func TestHeightFieldValidation(t *testing.T) {
	valid := func() ShapeDesc {
		return ShapeDesc{Kind: HeightField, Height: &HeightFieldDesc{Resolution: 3, SpacingX: 1, SpacingZ: 2, HeightStep: .5, Heights: make([]uint16, 9), Solid: []byte{0b1011}}}
	}
	if s := valid(); s.Validate() != nil || !s.InBounds(Identity()) {
		t.Fatal("valid height field rejected")
	}
	for name, mutate := range map[string]func(*ShapeDesc){
		"samples":    func(s *ShapeDesc) { s.Height.Heights = s.Height.Heights[:8] },
		"padding":    func(s *ShapeDesc) { s.Height.Solid[0] |= 1 << 4 },
		"spacing":    func(s *ShapeDesc) { s.Height.SpacingZ = 0 },
		"resolution": func(s *ShapeDesc) { s.Height.Resolution = 1 },
		"scale":      func(s *ShapeDesc) { s.Scale = Vec3{X: 1, Y: 1, Z: 1} },
		"kind":       func(s *ShapeDesc) { s.Kind = TriangleMesh },
		"extent":     func(s *ShapeDesc) { s.Height.Heights[4] = 65535; s.Height.HeightStep = 1 },
	} {
		s := valid()
		mutate(&s)
		if s.Validate() == nil {
			t.Fatalf("%s: invalid height field accepted", name)
		}
	}
	child := ShapeDesc{Kind: Compound, Children: []ShapeChild{{Pose: Identity(), Shape: valid()}}}
	if child.Validate() == nil {
		t.Fatal("height field accepted inside a compound")
	}
}

func TestQueryEnvelopeIncludesOrientedGeometry(t *testing.T) {
	q := Query{Kind: Sweep, Pose: Identity(), Shape: ShapeDesc{Kind: Capsule, Radius: .25, PointB: Vec3{Y: 1}}}
	q.Pose.Position = Vec3{X: CoordinateLimit - .5}
	if err := q.Validate(); err != nil {
		t.Fatal(err)
	}
	q.Translation.X = .3
	if q.Validate() == nil {
		t.Fatal("query radius crossed envelope")
	}
	q.Translation = Vec3{}
	q.Pose.Rotation = Quat{Z: float32(math.Sqrt(.5)), W: float32(math.Sqrt(.5))}
	if q.Validate() != nil {
		t.Fatal("inward rotated capsule rejected")
	}
	q.Pose.Rotation.Z *= -1
	if q.Validate() == nil {
		t.Fatal("rotated capsule endpoint crossed envelope")
	}
}
func TestTransformSpaces(t *testing.T) {
	p := Pose{Vec3{3, 4, 5}, Quat{Y: float32(math.Sqrt(.5)), W: float32(math.Sqrt(.5))}}
	v := Vec3{1, 2, 3}
	if got := p.Inverse().Transform(p.Transform(v)); got.Sub(v).Length() > 1e-5 {
		t.Fatal(got)
	}
	anchor := p.Compose(Pose{Vec3{Y: -1}, Quat{W: 1}})
	if abs(anchor.Position.Y-3) > 1e-5 {
		t.Fatal(anchor)
	}
}
func TestContactGenerationAndRestore(t *testing.T) {
	a := ColliderHandle{1, 1, 1}
	b := ColliderHandle{1, 2, 1}
	tr := ContactTracker{}
	e := ContactEvent{Pair: ContactPair{a, b, SolidContact}, Depth: 0}
	if out := tr.Update([]ContactEvent{e}, 1, 1, false); len(out) != 1 || out[0].Pair.Kind != SolidContact || out[0].Phase != Enter {
		t.Fatal(out)
	}
	if out := tr.Remove(a, Deleted, 2); len(out) != 1 || out[0].Reason != Deleted {
		t.Fatal(out)
	}
	a.Generation++
	e.Pair.A = a
	out := tr.Update([]ContactEvent{e}, 2, 2, true)
	if len(out) != 1 || out[0].Phase != RestoredContact || out[0].Reason != Restored {
		t.Fatal(out)
	}
}
func TestOwnerAggregationOverflow(t *testing.T) {
	src := []Hit{{Owner: 7}, {Owner: 7}, {Collider: ColliderHandle{1, 1, 1}}, {Collider: ColliderHandle{1, 2, 1}}}
	dst := make([]Hit, 1)
	r := AggregateOwners(src, dst)
	if r.Total != 3 || r.Count != 1 || !r.Incomplete {
		t.Fatal(r)
	}
}

func TestStaleHandleErrorUnwrapsToErrStale(t *testing.T) {
	h := Handle{World: 3, Index: 7, Generation: 2}
	err := fmt.Errorf("command: %w", &StaleHandleError{Handle: h})
	var stale *StaleHandleError
	if !errors.Is(err, ErrStale) || !errors.As(err, &stale) || stale.Handle != h {
		t.Fatalf("wrapped stale handle = %v", err)
	}
	if errors.As(ErrStale, &stale) {
		t.Fatal("bare ErrStale matched StaleHandleError")
	}
}

func TestContactTrackerBeginAndEndTrackExactTransitions(t *testing.T) {
	var tracker ContactTracker
	a, z := ColliderHandle{World: 1, Index: 4, Generation: 1}, ColliderHandle{World: 1, Index: 2, Generation: 1}
	enter, ok := tracker.Begin(ContactEvent{Pair: ContactPair{A: a, B: z, Kind: SensorContact}, OwnerA: 7, OwnerB: 9}, 3, 5, false)
	if !ok || enter.Phase != Enter || enter.Reason != Separated || enter.Pair.A != z || enter.OwnerA != 9 || enter.Frame != 3 || enter.Revision != 5 {
		t.Fatalf("begin did not report a canonical entry: %+v %v", enter, ok)
	}
	if _, ok := tracker.Begin(ContactEvent{Pair: ContactPair{A: z, B: a, Kind: SensorContact}}, 4, 5, false); ok {
		t.Fatal("a retained pair began again")
	}
	if !tracker.Retains(ContactPair{A: a, B: z, Kind: SensorContact}) || tracker.Retains(ContactPair{A: a, B: z, Kind: SolidContact}) {
		t.Fatal("retention ignores the pair's order or kind")
	}
	// Cleanup of either collider still ends a pair that began this way.
	if cleanup := tracker.Remove(a, Disabled, 6); len(cleanup) != 1 || cleanup[0].Phase != Exit || cleanup[0].Reason != Disabled {
		t.Fatalf("cleanup missed a begun pair: %+v", cleanup)
	}
	if _, ok := tracker.End(ContactPair{A: a, B: z, Kind: SensorContact}, 7, 6); ok {
		t.Fatal("a removed pair ended twice")
	}
	restored, _ := tracker.Begin(ContactEvent{Pair: ContactPair{A: a, B: z, Kind: SensorContact}}, 8, 6, true)
	if restored.Phase != RestoredContact || restored.Reason != Restored {
		t.Fatalf("restoring began an ordinary entry: %+v", restored)
	}
	exit, ok := tracker.End(ContactPair{A: a, B: z, Kind: SensorContact}, 9, 6)
	if !ok || exit.Phase != Exit || exit.Reason != Separated || exit.Frame != 9 || len(tracker.Current()) != 0 {
		t.Fatalf("end did not report a separation: %+v %v", exit, ok)
	}
}

func TestPoseMarginBounds(t *testing.T) {
	config := DefaultConfig()
	config.PoseMargin = 1
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, margin := range []float32{-1, 101, float32(math.Inf(1))} {
		config.PoseMargin = margin
		if err := config.Validate(); err == nil {
			t.Fatalf("pose margin %v was accepted", margin)
		}
	}
}
