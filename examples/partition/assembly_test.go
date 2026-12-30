package partition_test

import (
	"errors"
	"math"
	"testing"

	flat "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	solid "github.com/demiurgos-hub/golem-engine/examples/partition/world3d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/demiurgos-hub/golem-engine/golem/collision/cp"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	box "github.com/demiurgos-hub/golem-engine/golem/physics3d/box3d"
	native "github.com/jakecoffman/cp/v2"
)

func checkAssembly(t *testing.T, w *golem.Worker) {
	t.Helper()
	for _, id := range []int64{1, 2} {
		lead, grouped := w.AuthorityGroup(id)
		e, ok := w.Get(id)
		if !ok || !grouped || lead != 1 || w.AuthorityGeneration(id) == 0 || e.(interface{ Server() *golem.Server }).Server() != w.Server {
			t.Errorf("partial assembly on Worker %d at member %d", w.ID(), id)
		}
	}
}

// The lead has crossed x=0 on the first frame, while the trailer is still
// in the original region. Only the rotated trailer will hit the distant wall.
func driveAssembly(t *testing.T, s *golem.Server, flip p.Quat, remaps *int, removeWall func()) {
	t.Helper()
	workers := s.Workers()
	left, far := workers[0], workers[2]
	var departures, arrivals int
	for _, w := range workers {
		w.OnTransferReturn(func(golem.Entity, golem.WorkerID, error) { checkAssembly(t, w); departures-- })
		w.OnTransferSuspend(func(golem.Entity, golem.WorkerID) {
			checkAssembly(t, w)
			departures++
		})
		w.OnArrival(func(golem.Entity, golem.WorkerID) {
			checkAssembly(t, w)
			if *remaps != departures/2 {
				t.Errorf("arrival before remapping: %d departures, %d remaps", departures, *remaps)
			}
			arrivals++
		})
	}
	ctx := startGame(t, s)
	waitOnWorker(t, ctx, left, func() bool { return left.AuthorityGeneration(1) != 0 })
	landing := golem.TeleportTarget{Position: p.Vec3{X: 70}, Rotation: flip}
	if err := teleport(t, ctx, left, 2, landing); !errors.Is(err, golem.ErrAuthorityGroup) {
		t.Fatalf("individual trailer move: %v", err)
	}
	if err := teleport(t, ctx, left, 1, landing); err == nil {
		t.Fatal("trailer obstruction accepted")
	}
	if departures != 2 || arrivals != 2 || *remaps != 1 {
		t.Fatalf("callbacks on rejection: departed %d, arrived %d, remapped %d", departures, arrivals, *remaps)
	}
	onWorker(t, ctx, left, func() { checkAssembly(t, left) })
	onWorker(t, ctx, far, removeWall)
	for range 3 {
		check(t, teleport(t, ctx, left, 1, landing))
		onWorker(t, ctx, far, func() {
			trailer, ok := far.Get(2)
			if !ok {
				t.Error("missing trailer")
				return
			}
			x, y := trailer.Position()
			if math.Abs(float64(x-68)) > .001 || math.Abs(float64(y)) > .001 {
				t.Errorf("trailer at (%g,%g)", x, y)
			}
		})
		check(t, teleport(t, ctx, far, 1, golem.TeleportTarget{Position: p.Vec3{X: -10}, Rotation: p.Identity().Rotation}))
	}
	// Land the lead in the trailer's old volume without changing authority.
	check(t, teleport(t, ctx, left, 1, golem.TeleportTarget{Position: p.Vec3{X: -8}}))
	if departures != 14 || arrivals != 14 || *remaps != 8 {
		t.Errorf("departed %d, arrived %d, remapped %d", departures, arrivals, *remaps)
	}
}

func TestChipmunkTrailerRoundTrips(t *testing.T) {
	s := newRegions(t, golem.ServerConfig{})
	workers := s.Workers()
	backends := make([]*cp.CpBackend, len(workers))
	for i, w := range workers {
		flat.NewWorkerRuntime(w)
		backends[i] = cp.New()
		w.SetCollisionBackend(backends[i])
	}
	src, far := backends[1], backends[2]
	for i, x := range []float32{-1, 1} {
		id := int64(i + 1)
		check(t, workers[1].CreateEntity(flat.NewSyncedWalker(x, 0, 0, 0, id)))
		src.AddDynamic(id, collision.Circle{R: .25}, 1, 1, false, 2, 3, float64(x), 0)
	}
	helper := src.AddHelper(2, 3)
	shape := src.Space().AddShape(native.NewCircle(helper, .1, native.Vector{}))
	_, err := src.AddJoint(src.Body(1), helper, cp.JointDesc{Kind: cp.Pin})
	check(t, err)
	_, err = src.AddJoint(helper, src.Body(2), cp.JointDesc{Kind: cp.Pin})
	check(t, err)
	id, err := src.AddJoint(src.Body(1), src.Body(2), cp.JointDesc{Kind: cp.Motor})
	check(t, err)
	joint := src.Joint(id)
	var remaps int
	for i, b := range backends {
		b.OnTransfer(func(r cp.HandleRemap) {
			checkAssembly(t, workers[i])
			remaps++
			old := helper
			helper, shape, joint = r.Bodies[helper], r.Shapes[shape], r.Joints[joint]
			if b.Space().ContainsBody(old) {
				t.Error("old helper still present after remapping")
			}
			if len(r.Bodies) != 3 || len(r.Joints) != 3 || helper == nil || shape == nil || shape.Body() != helper || !b.Space().ContainsBody(helper) ||
				joint == nil || joint != b.Joint(id) || joint.A() != b.Body(1) || joint.B() != b.Body(2) {
				t.Error("incomplete Chipmunk remap")
			}
		})
	}
	far.Add(-1, collision.Circle{R: .25}, 1, 1, false)
	far.Update(-1, 68, 0)
	driveAssembly(t, s, p.Quat{Z: 1}, &remaps, func() {
		if far.Body(1) != nil || far.Body(2) != nil || far.Joint(id) != nil {
			t.Error("failed transfer left an assembly")
		}
		far.Remove(-1)
	})
}

type vehicle3D struct {
	*solid.SyncedWalker
	remap func(*golem.Worker, golem.PhysicsHandleRemap)
}

// OnPhysicsTransfer refreshes the game's retained handles on the new authority.
func (v *vehicle3D) OnPhysicsTransfer(r golem.PhysicsHandleRemap) { v.remap(v.Server().Worker(), r) }

func boxRegions(t *testing.T, s *golem.Server) []*box.World {
	t.Helper()
	cfg := p.DefaultConfig()
	cfg.TickRate, cfg.Gravity = 50, p.Vec3{}
	var worlds []*box.World
	for _, w := range s.Workers() {
		solid.NewWorkerRuntime(w)
		b, err := box.New(cfg)
		check(t, err)
		check(t, w.SetPhysicsWorld(b))
		worlds = append(worlds, b)
	}
	return worlds
}

func TestBox3DTrailerRoundTrips(t *testing.T) {
	s := newRegions(t, golem.ServerConfig{})
	worlds := boxRegions(t, s)
	src, far := worlds[1], worlds[2]
	shape, err := src.CreateShape(p.ShapeDesc{Kind: p.Sphere, Radius: .25})
	check(t, err)
	var bodies [3]p.BodyHandle
	var colliders [3]p.ColliderHandle
	for i := range bodies {
		d := p.DefaultBody(p.FreeDynamic)
		d.Pose.Position.X = float32(i - 1)
		bodies[i], err = src.CreateBody(d)
		check(t, err)
		colliders[i], err = src.CreateCollider(p.DefaultCollider(bodies[i], shape))
		check(t, err)
	}
	for i := range 2 {
		j := p.JointDesc{Kind: p.Weld, A: bodies[i], B: bodies[i+1], FrameA: p.Identity(), FrameB: p.Identity()}
		j.FrameA.Position.X = 1
		_, err = src.CreateJoint(j)
		check(t, err)
	}
	motor, err := src.CreateJoint(p.JointDesc{Kind: p.Motor, A: bodies[0], B: bodies[2], FrameA: p.Identity(), FrameB: p.Identity(), MaxForce: 5, MaxTorque: 5})
	check(t, err)
	check(t, src.Synchronize())
	lead := &vehicle3D{SyncedWalker: solid.NewSyncedWalker(-1, 0, 0, 0, 0, 1)}
	var remaps int
	lead.remap = func(w *golem.Worker, r golem.PhysicsHandleRemap) {
		checkAssembly(t, w)
		remaps++
		var ok bool
		dst := worlds[w.ID()]
		for i, old := range bodies {
			if r.Source == r.Destination {
				if _, err := dst.Body(old); !errors.Is(err, p.ErrStale) {
					t.Errorf("retired body %d still accessible: %v", i, err)
				}
			}
			if bodies[i], ok = r.Body(old); !ok || bodies[i] == old {
				t.Errorf("body %d not replaced", i)
			}
			if colliders[i], ok = r.Collider(colliders[i]); !ok {
				t.Errorf("missing collider %d", i)
			}
		}
		if shape, ok = r.Shape(shape); !ok {
			t.Error("missing shared shape")
		}
		if motor, ok = r.Joint(motor); !ok {
			t.Error("missing motor")
		}
		if r.Destination != w.ID() || dst.Metrics().Joints != 3 {
			t.Error("incomplete joint graph")
		}
		for i, id := range []int64{1, 0, 2} {
			state, err := dst.Body(bodies[i])
			if err != nil || state.Owner != id {
				t.Errorf("body %d owner %d, error %v", i, state.Owner, err)
			}
		}
	}
	start := s.Workers()[1]
	check(t, start.CreateEntity(lead))
	check(t, start.CreateEntity(solid.NewSyncedWalker(1, 0, 0, 0, 0, 2)))
	check(t, start.AttachPhysics(1, bodies[0], golem.PhysicsAttachmentConfig{}))
	check(t, start.AttachPhysics(2, bodies[2], golem.PhysicsAttachmentConfig{}))
	d := p.DefaultBody(p.Static)
	d.Pose.Position.X = 68
	wall, err := far.CreateBody(d)
	check(t, err)
	obstacle, err := far.CreateShape(p.ShapeDesc{Kind: p.Sphere, Radius: .25})
	check(t, err)
	_, err = far.CreateCollider(p.DefaultCollider(wall, obstacle))
	check(t, err)
	check(t, far.Synchronize())
	driveAssembly(t, s, p.Quat{Y: 1}, &remaps, func() {
		if m := far.Metrics(); m.Bodies != 1 || m.Shapes != 1 || m.Colliders != 1 || m.Joints != 0 {
			t.Errorf("rollback leaked objects: %+v", m)
		}
		if err := far.DestroyBody(wall, p.Deleted); err != nil {
			t.Error(err)
		}
	})
}
