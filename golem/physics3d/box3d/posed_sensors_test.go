package box3d

import (
	"errors"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

const (
	posedHitCategory    uint64 = 1 << 6
	posedSensorCategory uint64 = 1 << 13
)

// posedWorld is the configuration of a world whose bodies are placed by
// gameplay each tick: one discrete evaluation per frame and nothing to solve.
func posedWorld(t testing.TB) *World {
	t.Helper()
	config := p.DefaultConfig()
	config.Gravity, config.Continuous, config.Substeps = p.Vec3{}, false, 1
	w, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

type posedFixture struct {
	t     testing.TB
	w     *World
	frame uint64
	hit   p.ShapeHandle
	// evaluate reports contacts through EvaluateSensors instead of frames.
	evaluate bool
	// unlisted keeps detection spheres out of the spatial index.
	unlisted bool
}

// posedCadences runs a test once stepping frames and once evaluating sensors.
func posedCadences(t *testing.T, test func(*posedFixture)) {
	t.Run("frames", func(t *testing.T) { test(newPosedFixture(t, false)) })
	t.Run("sensors", func(t *testing.T) { test(newPosedFixture(t, true)) })
	t.Run("unlisted", func(t *testing.T) {
		f := newPosedFixture(t, true)
		f.unlisted = true
		test(f)
	})
}

func newPosedFixture(t testing.TB, evaluate bool) *posedFixture {
	t.Helper()
	f := &posedFixture{t: t, w: posedWorld(t), evaluate: evaluate}
	var err error
	if f.hit, err = f.w.CreateShape(p.ShapeDesc{Kind: p.Capsule, Radius: .5, PointA: p.Vec3{Y: .5}, PointB: p.Vec3{Y: 1.5}}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *posedFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *posedFixture) sphere(radius float32) p.ShapeHandle {
	f.t.Helper()
	shape, err := f.w.CreateShape(p.ShapeDesc{Kind: p.Sphere, Radius: radius})
	f.must(err)
	return shape
}

// being adds a kinematic body with a hit collider that only detection sensors meet.
func (f *posedFixture) being(owner int64, x, z float32) (p.BodyHandle, p.ColliderHandle) {
	f.t.Helper()
	desc := p.DefaultBody(p.Kinematic)
	desc.Pose.Position.X, desc.Pose.Position.Z, desc.GravityScale = x, z, 0
	body, err := f.w.CreateBody(desc)
	f.must(err)
	c := p.DefaultCollider(body, f.hit)
	c.Owner, c.Filter = owner, p.CollisionFilter{Category: posedHitCategory, Mask: posedSensorCategory}
	collider, err := f.w.CreateCollider(c)
	f.must(err)
	return body, collider
}

// sensor adds a detection sphere to a being's body.
func (f *posedFixture) sensor(body p.BodyHandle, owner int64, shape p.ShapeHandle) p.ColliderHandle {
	f.t.Helper()
	c := p.DefaultCollider(body, shape)
	c.Owner, c.Roles, c.Unlisted = owner, p.Roles{Sensor: true}, f.unlisted
	c.Filter = p.CollisionFilter{Category: posedSensorCategory, Mask: posedHitCategory}
	collider, err := f.w.CreateCollider(c)
	f.must(err)
	return collider
}

func (f *posedFixture) move(body p.BodyHandle, x float32) {
	f.t.Helper()
	pose := p.Identity()
	pose.Position.X = x
	f.must(f.w.SetPose(body, pose))
}

func (f *posedFixture) step() []p.ContactEvent {
	f.t.Helper()
	if f.evaluate {
		events, err := f.w.EvaluateSensors()
		f.must(err)
		return events
	}
	f.frame++
	result, err := f.w.Simulate(p.Frame{ID: f.frame, Delta: 1. / 60})
	f.must(err)
	f.must(f.w.Accept(f.frame))
	return result.Events
}

// transition is a sensor contact that began or ended, named by the visitor's owner.
type transition struct {
	visitor int64
	phase   p.ContactPhase
	reason  p.CleanupReason
}

func transitions(events []p.ContactEvent, sensor p.ColliderHandle) map[transition]int {
	out := map[transition]int{}
	for _, event := range events {
		if event.Pair.Kind != p.SensorContact || event.Phase == p.Stay {
			continue
		}
		visitor := event.OwnerB
		if event.Pair.B == sensor {
			visitor = event.OwnerA
		} else if event.Pair.A != sensor {
			continue
		}
		out[transition{visitor, event.Phase, event.Reason}]++
	}
	return out
}

func (f *posedFixture) expect(events []p.ContactEvent, sensor p.ColliderHandle, want ...transition) {
	f.t.Helper()
	got := transitions(events, sensor)
	if len(got) != len(want) {
		f.t.Fatalf("transitions = %v, want %v", got, want)
	}
	for _, w := range want {
		if got[w] != 1 {
			f.t.Fatalf("transitions = %v, want %v", got, want)
		}
	}
}

func TestPosedSensorReportsSleepingBodiesMovedByPose(t *testing.T) {
	posedCadences(t, func(f *posedFixture) {
		monster, _ := f.being(1, 0, 0)
		sensor := f.sensor(monster, 1, f.sphere(5))
		visitor, _ := f.being(2, 10, 0)
		f.expect(f.step(), sensor)
		// Stepped kinematic bodies at rest fall asleep; a sleeping sensor and visitor still report.
		for range 120 {
			f.expect(f.step(), sensor)
		}
		if state, err := f.w.Body(visitor); !f.evaluate && (err != nil || state.Awake) {
			f.t.Fatalf("visitor did not sleep: %+v %v", state, err)
		}
		f.move(visitor, 3)
		f.expect(f.step(), sensor, transition{2, p.Enter, p.Separated})
		for range 120 {
			f.expect(f.step(), sensor)
		}
		f.move(monster, -10)
		f.expect(f.step(), sensor, transition{2, p.Exit, p.Separated})
		f.move(monster, 0)
		f.move(visitor, 30)
		f.expect(f.step(), sensor)
		f.move(visitor, 3)
		f.expect(f.step(), sensor, transition{2, p.Enter, p.Separated})
	})
}

func TestPosedSensorIgnoresItsBodyOtherSensorsAndQueryOnlyColliders(t *testing.T) {
	posedCadences(t, func(f *posedFixture) {
		first, _ := f.being(1, 0, 0)
		firstSensor := f.sensor(first, 1, f.sphere(5))
		second, _ := f.being(2, 2, 0)
		secondSensor := f.sensor(second, 2, f.sphere(5))
		queryOnly := p.DefaultBody(p.Kinematic)
		queryOnly.Pose.Position.X = 1
		body, err := f.w.CreateBody(queryOnly)
		f.must(err)
		c := p.DefaultCollider(body, f.hit)
		c.Owner, c.Roles, c.Filter = 3, p.Roles{Query: true}, p.CollisionFilter{Category: posedHitCategory, Mask: posedSensorCategory}
		_, err = f.w.CreateCollider(c)
		f.must(err)
		events := f.step()
		f.expect(events, firstSensor, transition{2, p.Enter, p.Separated})
		f.expect(events, secondSensor, transition{1, p.Enter, p.Separated})
		for _, event := range events {
			if event.Pair.Kind == p.SolidContact {
				f.t.Fatalf("hit colliders produced a solid contact: %+v", event)
			}
		}
	})
}

func TestPosedSensorShapeChangeKeepsContactsAndHandle(t *testing.T) {
	posedCadences(t, func(f *posedFixture) {
		monster, _ := f.being(1, 0, 0)
		wide, narrow := f.sphere(8), f.sphere(4)
		sensor := f.sensor(monster, 1, wide)
		f.being(2, 3, 0)
		f.being(3, 7, 0)
		f.being(4, 12, 0)
		f.expect(f.step(), sensor, transition{2, p.Enter, p.Separated}, transition{3, p.Enter, p.Separated})
		// The narrow sphere, offset to x=10, keeps 3, loses 2 and gains 4 in one frame.
		offset := p.Identity()
		offset.Position.X = 10
		f.must(f.w.SetColliderShape(sensor, narrow, offset))
		f.expect(f.step(), sensor, transition{2, p.Exit, p.Separated}, transition{4, p.Enter, p.Separated})
		f.must(f.w.SetColliderShape(sensor, wide, p.Identity()))
		f.expect(f.step(), sensor, transition{2, p.Enter, p.Separated}, transition{4, p.Exit, p.Separated})
		f.must(f.w.DestroyShape(narrow))
		if err := f.w.DestroyShape(wide); err == nil {
			f.t.Fatal("the shape in use was destroyed")
		}
		if err := f.w.SetColliderShape(sensor, f.hit, p.Identity()); err == nil {
			f.t.Fatal("a sphere collider became a capsule in place")
		}
	})
}

func TestPosedVisitorShapeChangeKeepsContacts(t *testing.T) {
	posedCadences(t, func(f *posedFixture) {
		monster, _ := f.being(1, 0, 0)
		sensor := f.sensor(monster, 1, f.sphere(5))
		_, hit := f.being(2, 5.4, 0)
		f.expect(f.step(), sensor, transition{2, p.Enter, p.Separated})
		lying, err := f.w.CreateShape(p.ShapeDesc{Kind: p.Capsule, Radius: .35, PointA: p.Vec3{Y: .35, Z: -.6}, PointB: p.Vec3{Y: .35, Z: .6}})
		f.must(err)
		// The thinner lying capsule no longer reaches the sphere: an ordinary exit, not a replacement.
		f.must(f.w.SetColliderShape(hit, lying, p.Identity()))
		f.expect(f.step(), sensor, transition{2, p.Exit, p.Separated})
		f.must(f.w.SetColliderShape(hit, f.hit, p.Identity()))
		f.expect(f.step(), sensor, transition{2, p.Enter, p.Separated})
	})
}

func TestPosedColliderDisableEndsContactsAsDisabled(t *testing.T) {
	posedCadences(t, func(f *posedFixture) {
		monster, _ := f.being(1, 0, 0)
		sensor := f.sensor(monster, 1, f.sphere(5))
		_, hit := f.being(2, 3, 0)
		f.being(3, 4, 0)
		entered := []transition{{2, p.Enter, p.Separated}, {3, p.Enter, p.Separated}}
		disabled := []transition{{2, p.Exit, p.Disabled}, {3, p.Exit, p.Disabled}}
		f.expect(f.step(), sensor, entered...)

		// Off and on within one tick: the old contacts end as Disabled and everyone inside enters again.
		f.must(f.w.SetColliderEnabled(sensor, false))
		f.must(f.w.SetColliderEnabled(sensor, true))
		f.expect(f.step(), sensor, append(append([]transition(nil), disabled...), entered...)...)

		// Off across ticks reports nothing while off.
		f.must(f.w.SetColliderEnabled(sensor, false))
		f.expect(f.step(), sensor, disabled...)
		f.expect(f.step(), sensor)
		f.must(f.w.SetColliderEnabled(sensor, true))
		f.expect(f.step(), sensor, entered...)

		// A visitor whose hit collider is turned off leaves as Disabled and returns as an entry.
		f.must(f.w.SetColliderEnabled(hit, false))
		f.expect(f.step(), sensor, transition{2, p.Exit, p.Disabled})
		f.expect(f.step(), sensor)
		f.must(f.w.SetColliderEnabled(hit, true))
		f.expect(f.step(), sensor, transition{2, p.Enter, p.Separated})
	})
}

func TestPosedVisitorDeletionAndHandleReuse(t *testing.T) {
	posedCadences(t, func(f *posedFixture) {
		monster, _ := f.being(1, 0, 0)
		sensor := f.sensor(monster, 1, f.sphere(5))
		visitor, hit := f.being(2, 3, 0)
		f.expect(f.step(), sensor, transition{2, p.Enter, p.Separated})
		f.must(f.w.DestroyBody(visitor, p.Deleted))
		replacement, replacementHit := f.being(7, 3, 0)
		if replacement.Index != visitor.Index || replacementHit.Index != hit.Index {
			f.t.Fatal("fixture did not reuse the freed handle slots")
		}
		f.expect(f.step(), sensor, transition{2, p.Exit, p.Deleted}, transition{7, p.Enter, p.Separated})
		f.must(f.w.DestroyBody(replacement, p.Deleted))
		f.expect(f.step(), sensor, transition{7, p.Exit, p.Deleted})
		f.expect(f.step(), sensor)
	})
}

func TestSynchronizeRefreshesOnlyMovedKinematicBodies(t *testing.T) {
	f := newPosedFixture(t, false)
	moved, _ := f.being(1, 0, 0)
	still, _ := f.being(2, 5, 0)
	f.must(f.w.Synchronize())
	// A stale committed state would show that the still body was refreshed too.
	f.w.bodies[still].committed.Pose.Position.Y = 99
	f.move(moved, 3)
	f.must(f.w.Synchronize())
	if state, _ := f.w.Body(moved); state.Pose.Position.X != 3 {
		t.Fatalf("moved body was not published: %+v", state.Pose)
	}
	if state, _ := f.w.Body(still); state.Pose.Position.Y != 99 {
		t.Fatal("an unmoved kinematic body was refreshed")
	}
	dynamic := p.DefaultBody(p.FreeDynamic)
	dynamic.Pose.Position.X = 50
	body, err := f.w.CreateBody(dynamic)
	f.must(err)
	_, err = f.w.CreateCollider(p.DefaultCollider(body, f.hit))
	f.must(err)
	f.must(f.w.Synchronize())
	f.w.bodies[still].committed.Pose.Position.Y = 99
	f.move(moved, 4)
	f.must(f.w.Synchronize())
	if state, _ := f.w.Body(still); state.Pose.Position.Y == 99 {
		t.Fatal("a world with dynamic bodies skipped the full refresh")
	}
}

func TestPosedWorldServesOneCadence(t *testing.T) {
	framed := newPosedFixture(t, false)
	framed.step()
	if _, err := framed.w.EvaluateSensors(); !errors.Is(err, p.ErrUnsupported) {
		t.Fatal("a stepped world evaluated its sensors", err)
	}
	evaluated := newPosedFixture(t, true)
	evaluated.step()
	if _, err := evaluated.w.Simulate(p.Frame{ID: 1, Delta: 1. / 60}); !errors.Is(err, p.ErrUnsupported) {
		t.Fatal("a sensor-evaluated world was stepped", err)
	}
}

func TestUnlistedColliderIsASensorAloneAndSurvivesACheckpoint(t *testing.T) {
	config := p.DefaultConfig()
	config.Gravity, config.Continuous, config.Substeps, config.PoseMargin = p.Vec3{}, false, 1, .5
	w, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	shape, err := w.CreateShape(p.ShapeDesc{ID: "sphere", Kind: p.Sphere, Radius: 3})
	if err != nil {
		t.Fatal(err)
	}
	desc := p.DefaultBody(p.Kinematic)
	desc.ID = "monster"
	body, err := w.CreateBody(desc)
	if err != nil {
		t.Fatal(err)
	}
	c := p.DefaultCollider(body, shape)
	c.ID, c.Unlisted = "detection", true
	if _, err = w.CreateCollider(c); !errors.Is(err, p.ErrInvalid) {
		t.Fatal("a solid, queryable collider was unlisted", err)
	}
	c.Roles = p.Roles{Sensor: true}
	if _, err = w.CreateCollider(c); err != nil {
		t.Fatal(err)
	}
	if err = w.Synchronize(); err != nil {
		t.Fatal(err)
	}
	// Nothing finds an unlisted collider, even a query that admits sensors and non-query colliders.
	query := p.Query{Kind: p.Overlap, Mode: p.All, Shape: p.ShapeDesc{Kind: p.Sphere, Radius: 1}, Pose: p.Identity(),
		Filter: p.QueryFilter{Mask: ^uint64(0), IncludeNonQuery: true, Sensors: p.IncludeSensors}, Initial: p.ReportInitial}
	if result, err := w.Query(query, make([]p.Hit, 4)); err != nil || result.Total != 0 {
		t.Fatalf("a query found the unlisted collider: %+v %v", result, err)
	}
	checkpoint, err := w.CaptureCheckpoint("save", "source")
	if err != nil {
		t.Fatal(err)
	}
	if len(checkpoint.Colliders) != 1 || !checkpoint.Colliders[0].Unlisted || checkpoint.Config.PoseMargin != .5 {
		t.Fatalf("checkpoint lost the unlisted collider or the pose margin: %+v", checkpoint)
	}
	restore, err := w.PrepareRestore(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if err = restore.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, collider := range w.colliders {
		if !collider.desc.Unlisted || !collider.shapes[0].IsSensor() {
			t.Fatalf("restored collider is listed: %+v", collider.desc)
		}
	}
}
