package collisioncp

import (
	"math"
	"slices"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/jakecoffman/cp/v2"
)

func jointFixture(t *testing.T, b *CpBackend) (*cp.Body, *cp.Body) {
	t.Helper()
	for _, id := range []int64{1, 2} {
		b.AddDynamic(id, collision.Circle{R: .3}, 1, 1, false, 2, 3, float64(id), 0)
	}
	return b.Body(1), b.Body(2)
}

func mustJoint(t *testing.T, b *CpBackend, a, z *cp.Body, d JointDesc) JointID {
	t.Helper()
	id, err := b.AddJoint(a, z, d)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

var jointTypes = []JointDesc{
	{Kind: Pivot, AnchorA: cp.Vector{X: 1}},
	{Kind: Pin},
	{Kind: Slide, Min: .2, Max: 2},
	{Kind: Groove, GrooveA: cp.Vector{X: -2}, GrooveB: cp.Vector{X: 2}},
	{Kind: Gear, Phase: 1, Ratio: 2},
	{Kind: Ratchet, Phase: 1, RatchetStep: -.3},
	{Kind: RotaryLimit, Min: -1, Max: 2},
	{Kind: Motor, Rate: .75},
	{Kind: DampedSpring, Rest: 1, Stiffness: 2, Damping: .1},
	{Kind: DampedRotarySpring, Rest: -1, Stiffness: 1, Damping: .5},
}

func TestManagedJointLifecycle(t *testing.T) {
	for _, d := range jointTypes {
		b := New()
		a, z := jointFixture(t, b)
		id := mustJoint(t, b, a, z, d)
		c := b.Joint(id)
		c.SetMaxForce(.3)
		c.SetMaxBias(1.7)
		c.SetErrorBias(.015)
		c.SetCollideBodies(false)
		b.Step(.01)
		got, _, err := b.joints[id].snapshot()
		if err != nil || got.Kind != d.Kind || got.MaxForce != .3 || got.MaxBias != 1.7 || got.ErrorBias != .015 || !got.DisableCollision {
			t.Fatal(got, err)
		}
		b.Set(1, collision.AABB{W: 1, H: 3}, 2, 1, true)
		if b.Body(1) != a || b.Joint(id) != c {
			t.Fatal("Set split joint")
		}
		b.Remove(1)
		if b.Joint(id) != nil || b.space.ContainsConstraint(c) || b.RemoveJoint(id) || len(b.degree) != 0 {
			t.Fatal("stale joint")
		}
	}
}

func TestComponentFixedPivotAndHelpers(t *testing.T) {
	b := New()
	a, z := jointFixture(t, b)
	h := b.AddHelper(2, 3)
	mustJoint(t, b, a, h, JointDesc{Kind: Pin})
	mustJoint(t, b, h, z, JointDesc{Kind: Motor})
	mustJoint(t, b, a, z, JointDesc{Kind: Slide, Max: 3})
	pivot := cp.Vector{X: 1, Y: 1}
	id := mustJoint(t, b, b.Space().StaticBody, a, JointDesc{Kind: Pivot, GameplayPivot: true, AnchorA: pivot, AnchorB: cp.Vector{Y: 1}})
	b.AddDynamic(3, collision.Circle{R: .3}, 1, 1, false, 2, 3, 10, 0)
	mustJoint(t, b, b.Body(3), b.Space().StaticBody, JointDesc{Kind: Pivot, AnchorB: cp.Vector{X: 10}})
	a.SetAngle(math.Pi / 2)
	a.SetPosition(cp.Vector{X: 2, Y: 1})
	b.ReadBack(func(id int64, x, y float64) {
		if id == 1 && (x != 1 || y != 1) {
			t.Fatal("hinge moved", x, y)
		}
	})
	p, angle, ok, err := b.WorkerPose(1)
	if err != nil || !ok || angle != math.Pi/2 || p != collision.Vec2(pivot) {
		t.Fatal(p, angle, err)
	}
	g, err := b.WorkerComponent(2)
	if err != nil || !g.Anchored || !g.Jointed || !slices.Equal(g.IDs, []int64{1, 2}) {
		t.Fatal(g, err)
	}
	if !b.RemoveJoint(id) {
		t.Fatal("detach")
	}
	g, err = b.WorkerComponent(1)
	if err != nil || g.Anchored || !slices.Equal(g.IDs, []int64{1, 2}) {
		t.Fatal(g, err)
	}
}

func TestNonportableJoints(t *testing.T) {
	for _, mutate := range []func(*CpBackend, *cp.Constraint){
		func(_ *CpBackend, c *cp.Constraint) { c.UserData = 1 },
		func(_ *CpBackend, c *cp.Constraint) { c.PreSolve = func(*cp.Constraint, *cp.Space) {} },
		func(_ *CpBackend, c *cp.Constraint) { c.PostSolve = func(*cp.Constraint, *cp.Space) {} },
		func(_ *CpBackend, c *cp.Constraint) { c.Class.(*cp.DampedRotarySpring).SpringTorqueFunc = nil },
		func(b *CpBackend, c *cp.Constraint) { b.space.RemoveConstraint(c) },
		func(b *CpBackend, c *cp.Constraint) {
			b.space.AddConstraint(cp.NewPinJoint(c.A(), c.B(), cp.Vector{}, cp.Vector{}))
		},
	} {
		b := New()
		a, z := jointFixture(t, b)
		id := mustJoint(t, b, a, z, JointDesc{Kind: DampedRotarySpring})
		mutate(b, b.Joint(id))
		if _, err := b.WorkerComponent(1); err == nil {
			t.Fatal("accepted nonportable state")
		}
	}
	b := New()
	a, z := jointFixture(t, b)
	for _, d := range []JointDesc{{Kind: Gear}, {Kind: Groove}, {Kind: Ratchet}, {Kind: Motor, Rate: math.NaN()}, {Kind: RotaryLimit, Min: 2, Max: 1}} {
		if _, err := b.AddJoint(a, z, d); err == nil {
			t.Fatal(d)
		}
	}
}

func TestPivotReadbackDefaultsToBody(t *testing.T) {
	for _, mode := range []string{"friction", "pendulum", "managed"} {
		t.Run(mode, func(t *testing.T) {
			b := New()
			b.AddDynamic(1, collision.Circle{R: .25}, 1, 1, false, 1, 1, 5, 10)
			body, ground := b.Body(1), b.Space().StaticBody
			pivot := cp.Vector{Y: 10}
			b.Space().SetGravity(cp.Vector{Y: -10})
			switch mode {
			case "friction":
				f := b.Space().AddConstraint(cp.NewPivotJoint2(ground, body, cp.Vector{}, cp.Vector{}))
				f.SetMaxBias(0)
				f.SetMaxForce(1)
				body.SetVelocity(10, 0)
			case "pendulum":
				b.Space().AddConstraint(cp.NewPivotJoint(ground, body, pivot))
			case "managed":
				mustJoint(t, b, ground, body, JointDesc{Kind: Pivot, AnchorA: pivot, AnchorB: cp.Vector{X: -5}})
				if c, err := b.WorkerComponent(1); err != nil || !c.Anchored {
					t.Fatal("ordinary pivot lost fixed authority", c, err)
				}
			}
			for range 10 {
				b.Step(.05)
			}
			var read cp.Vector
			b.ReadBack(func(_ int64, x, y float64) { read = cp.Vector{X: x, Y: y} })
			p, _, ok, err := b.WorkerPose(1)
			if err != nil || !ok || read != body.Position() || cp.Vector(p) != read {
				t.Fatal("expected body position", body.Position(), read, p, err)
			}
			if _, err := b.PrepareTransfer(New(), moveIDs(1)); err == nil {
				t.Fatal("migrated fixed assembly")
			}
		})
	}
}

func TestGameplayPivotSelection(t *testing.T) {
	b := New()
	a, z := jointFixture(t, b)
	ground := b.Space().StaticBody
	d := JointDesc{Kind: Pivot, GameplayPivot: true, AnchorB: cp.Vector{Y: 3}}
	if _, err := b.AddJoint(a, z, d); err == nil {
		t.Fatal("accepted mobile gameplay pivot")
	}
	if _, err := b.AddJoint(a, ground, JointDesc{Kind: Motor, GameplayPivot: true}); err == nil {
		t.Fatal("accepted motor as gameplay pivot")
	}
	id := mustJoint(t, b, a, ground, d)
	if _, err := b.AddJoint(ground, a, d); err == nil {
		t.Fatal("accepted conflicting gameplay pivot")
	}
	if p, _, _, _ := b.WorkerPose(1); cp.Vector(p) != d.AnchorB {
		t.Fatal("wrong endpoint", p)
	}
	b.RemoveJoint(id)
	if p, _, _, _ := b.WorkerPose(1); cp.Vector(p) != a.Position() {
		t.Fatal("detached hinge still owns position", p)
	}
}

func TestKinematicPoseRemainsGameDriven(t *testing.T) {
	b := New()
	b.Add(1, collision.Circle{R: .25}, 1, 1, false)
	for range 2 {
		if _, _, found, err := b.WorkerPose(1); found || err != nil {
			t.Fatal("backend took over kinematic orientation", found, err)
		}
		b.Step(.05)
	}
}
