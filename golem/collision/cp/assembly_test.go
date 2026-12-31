package collisioncp

import (
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/jakecoffman/cp/v2"
)

func moveIDs(ids ...int64) collision.Transfer {
	var m collision.Transfer
	for _, id := range ids {
		m.Members = append(m.Members, collision.TransferMember{ID: id})
	}
	return m
}
func stageMove(t *testing.T, b, d *CpBackend, m collision.Transfer) collision.TransferStage {
	t.Helper()
	stage, err := b.probeMigration(d, m)
	if err != nil {
		t.Fatal(err)
	}
	if stage.Validate == nil || stage.Commit == nil {
		t.Fatal("empty stage")
	}
	if err := stage.Validate(); err != nil {
		t.Fatal(err)
	}
	return stage
}

func TestRoundTripJointRecords(t *testing.T) {
	for _, desc := range jointTypes {
		src, dst := New(), New()
		a, z := jointFixture(t, src)
		id := mustJoint(t, src, a, z, desc)
		c := src.Joint(id)
		c.SetCollideBodies(false)
		c.SetMaxForce(2)
		c.SetMaxBias(1.5)
		c.SetErrorBias(.005)
		if k, ok := c.Class.(*cp.SimpleMotor); ok {
			k.Rate = 1.3
		}
		if k, ok := c.Class.(*cp.RatchetJoint); ok {
			k.Angle = 2
		}
		want, angle, err := src.joints[id].snapshot()
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			stage := stageMove(t, src, dst, moveIDs(1, 2))
			if src.Joint(id) != c || dst.Joint(id) != nil {
				t.Fatal("early publication")
			}
			stage.Commit()
			if src.Joint(id) != nil || src.space.ContainsConstraint(c) || src.Body(1) != nil {
				t.Fatal("stale handle")
			}
			got, tooth, err := dst.joints[id].snapshot()
			if err != nil || got != want || tooth != angle {
				t.Fatal(desc.Kind, got, want, tooth, angle, err)
			}
			if c == dst.Joint(id) || dst.Joint(id).A() != dst.Body(1) || dst.Joint(id).B() != dst.Body(2) {
				t.Fatal("foreign joint endpoint")
			}
			c = dst.Joint(id)
			src, dst = dst, src
		}
		src.Step(.01)
	}
}

func TestTransferHelperAndHandleRemap(t *testing.T) {
	src, dst := New(), New()
	a, z := jointFixture(t, src)
	h := src.AddHelper(3, 4)
	h.SetPosition(cp.Vector{X: 1, Y: 1})
	one := src.space.AddShape(cp.NewCircle(h, .2, cp.Vector{Y: .3}))
	seg := src.space.AddShape(cp.NewSegment(h, cp.Vector{X: -.3}, cp.Vector{X: .3}, .1))
	base := src.entries[1].shape
	base.SetFilter(cp.NewShapeFilter(42, 1, 3))
	base.SetFriction(.3)
	base.SetElasticity(.75)
	base.SetSurfaceV(cp.Vector{X: 2})
	base.SetCollisionType(9)
	base.Class.(*cp.Circle).SetRadius(.33)
	a.SetVelocity(3, 4)
	a.SetForce(cp.Vector{X: 3, Y: 7})
	a.SetAngularVelocity(.8)
	a.SetTorque(7)
	mustJoint(t, src, a, h, JointDesc{Kind: Pin})
	mustJoint(t, src, h, z, JointDesc{Kind: Slide, Max: 2})
	id := mustJoint(t, src, z, a, JointDesc{Kind: Gear, Ratio: 2, Phase: 1})
	joint := src.Joint(id)
	m := moveIDs(1, 2)
	m.Teleport = true
	m.Angle = math.Pi / 2
	m.Translation = collision.Vec2{X: 10}
	m.Members[0].Position = collision.Vec2{X: 10, Y: 1}
	m.Members[1].Position = collision.Vec2{X: 10, Y: 2}
	var got HandleRemap
	dst.OnTransfer(func(r HandleRemap) { got = r })
	if _, err := src.probeMigration(dst, moveIDs(1)); err == nil {
		t.Fatal("split assembly")
	}
	dst.Add(7, collision.Circle{R: .1}, 1, 1, false)
	dst.Update(7, 8.7, 1)
	if _, err := src.probeMigration(dst, m); err == nil {
		t.Fatal("helper obstruction")
	}
	dst.Remove(7)
	stage := stageMove(t, src, dst, m)
	if dst.Body(1) != nil || src.Body(1) != a || src.Joint(id) != joint {
		t.Fatal("premature state")
	}
	stage.Commit()
	if got.Bodies != nil {
		t.Fatal("premature remap")
	}
	stage.After()
	if len(got.Bodies) != 3 || len(got.Shapes) != 4 || len(got.Joints) != 3 || got.Joints[joint] != dst.Joint(id) ||
		got.Bodies[a] != dst.Body(1) || got.Shapes[seg].Body() != got.Bodies[h] || got.Shapes[one].Body() != got.Bodies[h] || src.space.ContainsBody(h) {
		t.Fatal("incomplete remap")
	}
	newA, helper := got.Bodies[a], got.Bodies[h]
	s := got.Shapes[base]
	if helper.Position().Distance(cp.Vector{X: 9, Y: 1}) > 1e-8 || newA.Velocity().Distance(cp.Vector{X: -4, Y: 3}) > 1e-8 ||
		newA.Force().Distance(cp.Vector{X: -7, Y: 3}) > 1e-8 || newA.AngularVelocity() != .8 || newA.Torque() != 7 || newA.Mass() != 2 || newA.Moment() != 3 ||
		s.Filter != base.Filter || s.CollisionType() != 9 || s.Elasticity() != .75 || s.Friction() != .3 || s.Class.(*cp.Circle).Radius() != .33 ||
		nativeField[cp.Vector](s, "surfaceV").Distance(cp.Vector{Y: 2}) > 1e-8 || dst.joints[id].desc.Phase != 1+math.Pi/2 {
		t.Fatal("lost body configuration or transform")
	}
	dst.Step(.01)
}

func TestTransferSleeping(t *testing.T) {
	a, b := New(), New()
	x, y := jointFixture(t, a)
	id := mustJoint(t, a, x, y, JointDesc{Kind: Pin})
	a.space.SleepTimeThreshold = .02
	b.space.SleepTimeThreshold = .02
	for range 6 {
		a.Step(.01)
	}
	if !x.IsSleeping() || !y.IsSleeping() {
		t.Fatal("not asleep before transfer")
	}
	previous := x.IdleTime()
	stage := stageMove(t, a, b, moveIDs(1, 2))
	if !x.IsSleeping() {
		t.Fatal("woke during prepare")
	}
	stage.Commit()
	if !b.Body(1).IsSleeping() || !b.Body(2).IsSleeping() || b.Body(1).IdleTime() != previous || b.Joint(id) == nil {
		t.Fatal("lost sleep")
	}
	n := 0
	b.ReadBack(func(int64, float64, float64) { n++ })
	if n != 2 {
		t.Fatal("missing sleeping readback")
	}
	b.SetVelocity(1, 2, 0)
	if b.Body(2).IsSleeping() {
		t.Fatal("failed to wake assembly")
	}
	b.Step(.01)
}

func TestTeleportWakesSleepingAssembly(t *testing.T) {
	for _, local := range []bool{true, false} {
		src, dst := New(), New()
		if local {
			dst = src
		}
		src.space.SleepTimeThreshold = .2
		dst.space.SleepTimeThreshold = .2
		src.space.SetGravity(cp.Vector{Y: -10})
		dst.space.SetGravity(cp.Vector{Y: -10})
		src.space.AddShape(cp.NewSegment(src.space.StaticBody, cp.Vector{X: -10}, cp.Vector{X: 10}, 0))
		src.AddDynamic(1, collision.AABB{W: 1, H: 1}, 1, 1, false, 1, 1, 0, .5)
		helper := src.AddHelper(1, 1)
		helper.SetPosition(cp.Vector{X: 2, Y: .5})
		src.space.AddShape(cp.NewBox(helper, 1, 1, 0))
		j := mustJoint(t, src, src.Body(1), helper, JointDesc{Kind: Pin})
		for range 60 {
			src.Step(.05)
		}
		m := moveIDs(1)
		m.Teleport = true
		m.Translation.Y = 20
		m.Members[0].Position.Y = src.Body(1).Position().Y + m.Translation.Y
		stage := stageMove(t, src, dst, m)
		if !src.Body(1).IsSleeping() || !helper.IsSleeping() {
			t.Fatal("expected resting assembly through preparation")
		}
		stage.Commit()
		if dst.Body(1).IsSleeping() || dst.Joint(j).B().IsSleeping() {
			t.Fatal("teleport retained sleep")
		}
		for range 20 {
			dst.Step(.05)
		}
		if dst.Body(1).Position().Y > 19 || dst.Joint(j).B().Position().Y > 19 {
			t.Fatal("assembly suspended after teleport")
		}
	}
}

func TestSchemaUpgradeLeavesNoSourceBody(t *testing.T) {
	a, b := New(), New()
	a.Add(1, collision.Circle{R: 1}, 1, 1, false)
	original := a.Body(1)
	a.AddDynamic(1, collision.AABB{W: 2, H: 1}, 1, 1, false, 2, 3, 7, 0)
	if a.space.ContainsBody(original) {
		t.Fatal("schema shape survived upgrade")
	}
	stageMove(t, a, b, moveIDs(1)).Commit()
	a.space.EachBody(func(*cp.Body) { t.Fatal("orphaned body after migration") })
	a.space.EachShape(func(*cp.Shape) { t.Fatal("orphaned shape after migration") })
	if b.Body(1).GetType() != cp.BODY_DYNAMIC {
		t.Fatal("lost dynamic body")
	}
}

func TestTransferPlacementAndRejection(t *testing.T) {
	src, dst := New(), New()
	a, z := jointFixture(t, src)
	id := mustJoint(t, src, a, z, JointDesc{Kind: Motor})
	m := moveIDs(1, 2)
	m.Members[0].ReplaceReplica = true
	proxy, err := src.ProjectBody(1)
	if err != nil {
		t.Fatal(err)
	}
	if err = proxy(dst, nil); err != nil {
		t.Fatal(err)
	}
	previous := dst.Body(1)
	static := dst.space.AddShape(cp.NewBox2(dst.space.StaticBody, cp.BB{L: 2.1, R: 3, B: -1, T: 1}, 0))
	if _, err = src.probeMigration(dst, m); err == nil {
		t.Fatal("missed last member")
	}
	if src.Joint(id) == nil || a != src.Body(1) || dst.Body(1) != previous || dst.Body(2) != nil {
		t.Fatal("rejection changed live state")
	}
	m.MaxPenetration = .21
	stage := stageMove(t, src, dst, m)
	src.Joint(id).Class.(*cp.SimpleMotor).Rate = 2
	if stage.Validate() == nil {
		t.Fatal("missed changed joint")
	}
	dst.space.RemoveShape(static)
	stage = stageMove(t, src, dst, m)
	dst.Remove(1)
	stage.Commit()
	if dst.Body(1).GetType() != cp.BODY_DYNAMIC || dst.Body(2) == nil {
		t.Fatal("bad adoption")
	}
}

func TestTransferLocalRotatedBoxAndDeferredCircle(t *testing.T) {
	b := New()
	b.Add(1, collision.Circle{R: .2}, 1, 1, false)
	b.Update(1, 2, 0)
	b.Add(2, collision.Circle{R: .2}, 1, 1, false)
	b.Update(2, 4, 0)
	m := moveIDs(1)
	m.Teleport = true
	m.Members[0].Position = collision.Vec2{X: 4}
	if _, err := b.probeMigration(b, m); err == nil || b.circles.disabled {
		t.Fatal("deferred placement")
	}
	m.Members[0].Position = collision.Vec2{X: 3}
	stageMove(t, b, b, m).Commit()
	if b.Body(1).Position().X != 3 {
		t.Fatal("deferred move")
	}
	b.Set(1, collision.AABB{W: 4, H: .2}, 1, 1, false)
	m.Members[0].Position = collision.Vec2{X: 4, Y: 1.9}
	m.Angle = math.Pi / 2
	if _, err := b.probeMigration(b, m); err == nil {
		t.Fatal("missed circle vs rotated box")
	}
	m.MaxPenetration = .31
	stageMove(t, b, b, m).Commit()
	if b.Body(1).Angle() != math.Pi/2 {
		t.Fatal("rotation")
	}
}

func TestTransferRejectsNativeState(t *testing.T) {
	for _, invalid := range []any{nil, 1, new(int), (*cp.Space)(nil), &struct{ Field string }{}} {
		if nativeField[int](invalid, "Field") != nil {
			t.Fatal("accepted invalid native field")
		}
	}
	if transferReady(nil) == nil || checkIntegration(nil) == nil {
		t.Fatal("accepted missing native solver state")
	}
	for i, mutate := range []func(*CpBackend, *cp.Body){
		func(_ *CpBackend, a *cp.Body) {
			a.SetVelocityUpdateFunc(func(*cp.Body, cp.Vector, float64, float64) {})
		},
		func(_ *CpBackend, a *cp.Body) { a.SetPositionUpdateFunc(func(*cp.Body, float64) {}) },
		func(b *CpBackend, _ *cp.Body) { b.entries[1].shape.UserData = map[int]int{} },
		func(b *CpBackend, _ *cp.Body) { b.space.AddPostStepCallback(nil, nil, nil) },
		func(b *CpBackend, _ *cp.Body) { b.space.NewCollisionHandler(0, 2).UserData = 1 },
		func(b *CpBackend, _ *cp.Body) { b.space.NewWildcardCollisionHandler(0).UserData = 1 },
		func(b *CpBackend, a *cp.Body) { b.space.AddConstraint(cp.NewSimpleMotor(a, b.Body(2), 1)) },
		func(b *CpBackend, a *cp.Body) { mustJoint(t, b, a, b.space.StaticBody, JointDesc{Kind: Pivot}) },
		func(b *CpBackend, a *cp.Body) {
			j := mustJoint(t, b, a, b.Body(2), JointDesc{Kind: DampedSpring})
			b.Joint(j).Class.(*cp.DampedSpring).SpringForceFunc = nil
		},
	} {
		b, d := New(), New()
		a, _ := jointFixture(t, b)
		mutate(b, a)
		if _, err := b.probeMigration(d, moveIDs(1, 2)); err == nil || b.Body(1) != a || len(d.entries) != 0 {
			t.Fatal("unsafe transfer", i)
		}
	}
}

func TestTransferScopesCollisionHandlers(t *testing.T) {
	src, dst := New(), New()
	a, _ := jointFixture(t, src)
	for _, b := range []*CpBackend{src, dst} {
		b.space.NewCollisionHandler(77, 78).UserData = b
		b.space.NewWildcardCollisionHandler(79).UserData = b
	}
	helper := src.AddHelper(1, 1)
	helper.SetPosition(cp.Vector{X: 3})
	shape := src.space.AddShape(cp.NewCircle(helper, .25, cp.Vector{}))
	shape.SetCollisionType(30)
	mustJoint(t, src, a, helper, JointDesc{Kind: Pin})
	stage := stageMove(t, src, dst, moveIDs(1))
	dst.space.NewCollisionHandler(1, 30).UserData = dst
	if stage.Validate() == nil || src.Body(1) != a || dst.Body(1) != nil {
		t.Fatal("late destination handler for helper missed")
	}
	shape.SetCollisionType(78)
	if _, err := src.probeMigration(New(), moveIDs(1)); err == nil {
		t.Fatal("source handler for helper missed")
	}
}

func TestCaptureBodyChecksCollisionHandlers(t *testing.T) {
	src, dst := New(), New()
	jointFixture(t, src)
	src.space.NewCollisionHandler(77, 78).UserData = src
	install, ok := src.CaptureBody(1)
	if !ok {
		t.Fatal("unrelated handler blocked capture")
	}
	dst.space.NewCollisionHandler(0, 1).UserData = dst
	install(dst)
	if dst.Body(1) != nil {
		t.Fatal("installed into incompatible space")
	}
	src.space.NewWildcardCollisionHandler(0).UserData = src
	if _, ok := src.CaptureBody(1); ok {
		t.Fatal("captured nonportable body")
	}
}

func TestTransferRejectsWildcardSeparation(t *testing.T) {
	for _, onProxy := range []bool{false, true} {
		src, dst := New(), New()
		src.AddDynamic(1, collision.Circle{R: .5}, 1, 1, true, 1, 1, 0, 0)
		b := src
		m := moveIDs(1)
		if onProxy {
			b = dst
			project, err := src.ProjectBody(1)
			if err != nil {
				t.Fatal(err)
			}
			if err := project(dst, nil); err != nil {
				t.Fatal(err)
			}
			m.Members[0].ReplaceReplica = true
		}
		b.Add(2, collision.Circle{R: 1}, 1, 1, true)
		b.entries[2].shape.SetCollisionType(77)
		called := false
		b.space.NewWildcardCollisionHandler(77).SeparateFunc = func(*cp.Arbiter, *cp.Space, any) { called = true }
		b.Step(.01)
		if _, err := src.probeMigration(dst, m); err == nil || called {
			t.Fatal("active wildcard callback not protected")
		}
		b.Remove(1)
		if !called {
			t.Fatal("fixture did not exercise separation")
		}
	}
}

func TestProjectionFollowsFixedHinge(t *testing.T) {
	src, dst := New(), New()
	src.AddDynamic(1, collision.AABB{W: 3, H: .2}, 1, 1, false, 3, 7, 1.5, 0)
	a := src.Body(1)
	mustJoint(t, src, src.space.StaticBody, a, JointDesc{Kind: Pivot, AnchorB: cp.Vector{X: -1.5}})
	a.SetAngularVelocity(1)
	proxy, err := src.ProjectBody(1)
	if err != nil {
		t.Fatal(err)
	}
	a.SetAngle(math.Pi / 2)
	a.SetPosition(cp.Vector{Y: 1.5})
	if err = proxy(dst, nil); err != nil {
		t.Fatal(err)
	}
	p := dst.Body(1)
	if p.GetType() != cp.BODY_KINEMATIC || p.Position().X != 1.5 || len(dst.joints) != 0 {
		t.Fatal("not detached")
	}
	proxy, err = src.ProjectBody(1)
	if err != nil {
		t.Fatal(err)
	}
	if err = proxy(dst, nil); err != nil {
		t.Fatal(err)
	}
	dst.Step(.05)
	if dst.Body(1) != p || p.Position().Y != 1.5 || p.Angle() != math.Pi/2 {
		t.Fatal("wrong origin or local simulation")
	}
	if err := src.TryTeleportBody(1, 100, 100); err == nil || !reflect.DeepEqual(a.Position(), cp.Vector{Y: 1.5}) {
		t.Fatal("detached hinge")
	}
}

func TestRemoveProjectionRetainsReplacements(t *testing.T) {
	a, b := New(), New()
	a.Add(1, collision.Circle{R: 1}, 1, 1, false)
	project, err := a.ProjectBody(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := project(b, nil); err != nil {
		t.Fatal(err)
	}
	b.RemoveProjection(1)
	if b.Body(1) != nil {
		t.Fatal("left the remote body installed")
	}
	if err := project(b, nil); err != nil {
		t.Fatal(err)
	}
	b.AddDynamic(1, collision.Circle{R: 2}, 1, 1, false, 1, 1, 0, 0)
	local := b.Body(1)
	b.RemoveProjection(1)
	if local == nil || b.Body(1) != local || !b.Space().ContainsBody(local) {
		t.Fatal("cleanup removed a local replacement")
	}
}

func TestConcurrentAssemblyTransfer(t *testing.T) {
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			a, b := New(), New()
			x, y := jointFixture(t, a)
			mustJoint(t, a, x, y, JointDesc{Kind: Motor})
			for range 20 {
				stage, err := a.probeMigration(b, moveIDs(1, 2))
				if err != nil {
					t.Error(err)
					return
				}
				stage.Commit()
				b.Step(.01)
				a, b = b, a
			}
		})
	}
	wg.Wait()
}

func TestMigrationParking(t *testing.T) {
	for _, reject := range []bool{false, true} {
		src, dst := New(), New()
		a, z := jointFixture(t, src)
		j := mustJoint(t, src, a, z, JointDesc{Kind: Pivot})
		joint := src.Joint(j)
		a.SetVelocity(3, 4)
		a.SetForce(cp.Vector{X: 1, Y: 2})
		move := moveIDs(1, 2)
		im, park, err := src.ExportMigration(move.Members, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = park.Suspend(); err != nil {
			t.Fatal(err)
		}
		src.Step(.05)
		if src.Body(1) == a || src.Joint(j) != nil || src.space.ContainsBody(a) {
			t.Fatal("stepped source handles")
		}
		if reject {
			park.Resume()
			if src.Body(1) != a || src.Body(2) != z || src.Joint(j) != joint || a.Velocity() != (cp.Vector{X: 3, Y: 4}) || a.Force() != (cp.Vector{X: 1, Y: 2}) {
				t.Fatal("failed to restore parked handles")
			}
			src.Step(.05)
		} else {
			stage, err := im.Stage(dst, move)
			if err != nil {
				t.Fatal(err)
			}
			stage.Commit()
			park.Retire()
			if src.Body(1) != nil || dst.Body(1) == nil || dst.Joint(j) == nil {
				t.Fatal("wrong settlement")
			}
			dst.Step(.05)
		}
	}
}

// Exercise the destination against the exported image while retaining
// the ability to inject source changes before committing the test move.
func (b *CpBackend) probeMigration(dst collision.Backend, move collision.Transfer) (collision.TransferStage, error) {
	if b == dst {
		return b.PrepareLocal(move)
	}
	image, park, err := b.ExportMigration(move.Members, nil)
	if err != nil || image == nil {
		return collision.TransferStage{}, err
	}
	stage, err := image.Stage(dst, move)
	if err != nil {
		return collision.TransferStage{}, err
	}
	validate, commit := stage.Validate, stage.Commit
	stage.Validate = func() error {
		now, err := b.captureAssembly(move.Members)
		if err != nil {
			return err
		}
		if !image.(*sourceImage).unchanged(now) {
			return fmt.Errorf("assembly changed")
		}

		return validate()
	}
	stage.Commit = func() {
		if err := park.Suspend(); err != nil {
			panic(err)
		}
		commit()
		park.Retire()
	}
	return stage, nil
}

func TestTeleportNotificationLifetime(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		src, dst := New(), New()
		shape := collision.Circle{R: 1}
		src.AddDynamic(1, shape, 1, 1, false, 1, 1, 0, 0)
		src.SetTeleportGuard(func(int64) bool { return false })
		if src.TryTeleportBody(1, 1, 0) == nil || src.TakeBodyTeleport(1) {
			t.Fatal("rejected teleport")
		}
		src.SetTeleportGuard(nil)
		src.TeleportBody(1, 2, 0)
		move := moveIDs(1)
		im, park, err := src.ExportMigration(move.Members, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := park.Suspend(); err != nil {
			t.Fatal(err)
		}
		if src.TakeBodyTeleport(1) {
			t.Fatal("guard inherited notification")
		}
		if rollback {
			park.Resume()
			dst = src
		} else {
			stage, err := im.Stage(dst, move)
			if err != nil {
				t.Fatal(err)
			}
			stage.Commit()
			park.Retire()
		}
		if !dst.TakeBodyTeleport(1) || dst.TakeBodyTeleport(1) {
			t.Fatal("lost or repeated reset", rollback)
		}
		dst.TeleportBody(1, 4, 0)
		dst.AddDynamic(1, shape, 1, 1, false, 1, 1, 0, 0)
		if dst.TakeBodyTeleport(1) {
			t.Fatal("replacement inherited reset")
		}
		dst.Remove(1)
		dst.Add(1, shape, 1, 1, false)
		dst.TeleportBody(1, 5, 0)
		if dst.TakeBodyTeleport(1) {
			t.Fatal("kinematic reset")
		}
	}
}
