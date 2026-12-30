package box3d_test

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestAssemblyStaticPivotReplica(t *testing.T) {
	src, dst := motionWorld(t), motionWorld(t)
	src.EnableWorkerHingePivots()
	fixed, err := src.CreateBody(p.DefaultBody(p.Static))
	if err != nil {
		t.Fatal(err)
	}
	d := p.DefaultBody(p.FreeDynamic)
	d.Pose.Position.X, d.Anchor.Position.X, d.Owner = 1, -1, 21
	door, err := src.CreateBody(d)
	if err != nil {
		t.Fatal(err)
	}
	shape, err := src.CreateShape(p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 1, Y: .2, Z: .1}})
	if err != nil {
		t.Fatal(err)
	}
	c := p.DefaultCollider(door, shape)
	c.Owner = 21
	if _, err = src.CreateCollider(c); err != nil {
		t.Fatal(err)
	}
	hinge, err := src.CreateJoint(p.JointDesc{Kind: p.Hinge, A: fixed, B: door, FrameA: p.Identity(), FrameB: d.Anchor, Drive: true, Speed: 2, MaxTorque: 50})
	if err != nil {
		t.Fatal(err)
	}
	other, err := src.CreateBody(p.DefaultBody(p.FreeDynamic))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = src.CreateJoint(p.JointDesc{Kind: p.Weld, A: other, B: fixed, FrameA: p.Identity(), FrameB: p.Identity()}); err != nil {
		t.Fatal(err)
	}
	if err = src.Synchronize(); err != nil {
		t.Fatal(err)
	}
	if component, anchored, err := src.JointComponent(door); err != nil || !anchored || len(component) != 1 || component[0] != door {
		t.Fatal(component, anchored, err)
	}
	if _, _, err = src.CaptureAssembly([]p.BodyHandle{door}); !errors.Is(err, p.ErrUnsupported) {
		t.Fatal("anchored assembly accepted", err)
	}
	if _, _, _, err = src.CaptureBody(door); !errors.Is(err, p.ErrUnsupported) {
		t.Fatal("single body migration would break the joint", err)
	}
	var proxy p.BodyHandle
	for tick := uint64(1); tick <= 12; tick++ {
		step(t, src, tick)
		im, colliders, shapes, err := src.CaptureReplica(door)
		if err != nil || im.Description.Mode != p.Kinematic {
			t.Fatal(im, err)
		}
		if tick == 1 {
			proxy, err = dst.ImportBody(im, colliders, shapes)
		} else {
			err = dst.CorrectBody(proxy, im)
		}
		if err != nil {
			t.Fatal(err)
		}
		step(t, dst, tick)
		a, _ := src.Body(door)
		b, _ := dst.Body(proxy)
		axis := p.Vec3{X: 1}
		if a.Anchor.Position != (p.Vec3{}) || b.Pose.Position != a.Pose.Position ||
			b.Pose.Rotation.Rotate(axis).Sub(a.Pose.Rotation.Rotate(axis)).Length() > 1e-6 ||
			b.Anchor.Position.Sub(a.Anchor.Position).Length() > 1e-6 || b.AngularVelocity != (p.Vec3{}) || dst.Metrics().Joints != 0 {
			t.Fatalf("tick %d: door %+v proxy %+v", tick, a, b)
		}
		if tick == 12 && a.Pose.Position.Y < .3 {
			t.Fatal("door did not rotate", a)
		}
		q := p.Query{Kind: p.Overlap, Mode: p.All, Shape: p.ShapeDesc{Kind: p.Sphere, Radius: .15}, Pose: a.Pose, Filter: p.QueryFilter{Mask: 1}}
		hits := make([]p.Hit, 2)
		if result, err := dst.Query(q, hits); err != nil || result.Count != 1 || hits[0].Owner != 21 {
			t.Fatal("proxy not collidable", result, hits, err)
		}
	}
	if err = src.DestroyJoint(hinge); err != nil {
		t.Fatal(err)
	}
	if component, anchored, err := src.JointComponent(door); component != nil || anchored || err != nil {
		t.Fatal(component, anchored, err)
	}
}

func TestStaticHingeAnchorAcrossSynchronization(t *testing.T) {
	for _, worker := range []bool{false, true} {
		for _, change := range []string{"break", "disable", "pose"} {
			name := "ordinary"
			if worker {
				name = "partitioned"
			}
			t.Run(name+"/"+change, func(t *testing.T) {
				w := motionWorld(t)
				if worker {
					w.EnableWorkerHingePivots()
				}
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				base := p.DefaultBody(p.Static)
				base.ID = "wall"
				fixed, err := w.CreateBody(base)
				must(err)
				d := p.DefaultBody(p.FreeDynamic)
				d.ID, d.Pose.Position.X, d.Anchor.Position.X = "door", 1, -1
				h, err := w.CreateBody(d)
				must(err)
				shape, err := w.CreateShape(p.ShapeDesc{ID: "slab", Kind: p.Box, HalfExtents: p.Vec3{X: 1, Y: .2, Z: .1}})
				must(err)
				collider := p.DefaultCollider(h, shape)
				collider.ID = "surface"
				_, err = w.CreateCollider(collider)
				must(err)
				j, err := w.CreateJoint(p.JointDesc{ID: "hinge", Kind: p.Hinge, A: fixed, B: h,
					FrameA: p.Identity(), FrameB: d.Anchor, Drive: true, Speed: 2, MaxTorque: 50})
				must(err)
				step(t, w, 1)
				before, err := w.Body(h)
				must(err)
				solved := before.Pose.Compose(d.Anchor)
				if solved.Position == (p.Vec3{}) {
					t.Fatal("fixture requires solver drift")
				}
				if worker {
					if before.Anchor.Position != (p.Vec3{}) {
						t.Fatal("pivot moved", before.Anchor)
					}
				} else {
					if before.Anchor != solved {
						t.Fatal("incorrect local anchor", before.Anchor, solved)
					}
					checkpoint, err := w.CaptureCheckpoint("swing", "door")
					must(err)
					restore, err := w.PrepareRestore(checkpoint)
					must(err)
					defer restore.Discard()
					restored, ok := restore.FindBody("door")
					if !ok || restored.Anchor != solved {
						t.Fatal("restored hinge anchor", restored.Anchor, solved)
					}
				}
				switch change {
				case "break":
					must(w.DestroyJoint(j))
				case "disable":
					must(w.SetEnabled(h, false))
				case "pose":
					moved := before.Pose
					moved.Position.X++
					must(w.SetPose(h, moved))
				}
				must(w.Synchronize())
				after, err := w.Body(h)
				must(err)
				if change == "pose" {
					if after.Anchor == before.Anchor || after.Anchor != after.Pose.Compose(d.Anchor) {
						t.Fatal("pivot hid a direct pose edit", after)
					}
					return
				}
				if after.Anchor != before.Anchor {
					t.Fatal("synchronization moved a bound anchor", before.Anchor, after.Anchor)
				}
				step(t, w, 2)
				after, err = w.Body(h)
				must(err)
				if after.Anchor != after.Pose.Compose(d.Anchor) {
					t.Fatal("stale pivot after hinge change", after)
				}
			})
		}
	}
}

func TestTeleportBodyWakesSleepingCrate(t *testing.T) {
	w := recoveryWorld(t, p.Vec3{Y: -10})
	add(t, w, p.Static, p.Vec3{Y: -.5}, p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 4, Y: .5, Z: 4}})
	body, _ := add(t, w, p.FreeDynamic, p.Vec3{Y: .5}, p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: .5, Y: .5, Z: .5}})
	for tick := uint64(1); tick <= 60; tick++ {
		step(t, w, tick)
	}
	before, err := w.Body(body)
	if err != nil || before.Awake {
		t.Fatal("crate did not sleep", before, err)
	}
	if err := w.TeleportBody(body, p.Pose{}); !errors.Is(err, p.ErrInvalid) {
		t.Fatal("accepted invalid teleport", err)
	}
	if state, err := w.Body(body); err != nil || state != before {
		t.Fatal("rejected teleport changed crate", state, err)
	}
	target := p.Identity()
	target.Position.Y = 20
	if err := w.TeleportBody(body, target); err != nil {
		t.Fatal(err)
	}
	if err := w.Synchronize(); err != nil {
		t.Fatal(err)
	}
	step(t, w, 61)
	if after, err := w.Body(body); err != nil || !after.Awake || after.Pose.Position.Y >= 20 {
		t.Fatal("teleported crate is suspended", after, err)
	}
}

func TestAssemblySleepingContactRebuild(t *testing.T) {
	src := recoveryWorld(t, p.Vec3{Y: -10})
	base, _ := add(t, src, p.Kinematic, p.Vec3{Y: -.5}, p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 2, Y: .5, Z: 2}})
	crate, _ := add(t, src, p.FreeDynamic, p.Vec3{Y: .5}, p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: .5, Y: .5, Z: .5}})
	for tick := uint64(1); tick <= 60; tick++ {
		step(t, src, tick)
	}
	image, _, err := src.CaptureAssembly([]p.BodyHandle{base, crate})
	if err != nil || image.Bodies[0].Description.Awake || image.Bodies[1].Description.Awake {
		t.Fatal("crate and platform must start asleep", err)
	}
	for _, change := range []string{"separate", "disable", "wake"} {
		t.Run(change, func(t *testing.T) {
			dst := recoveryWorld(t, p.Vec3{Y: -10})
			h, err := dst.ImportAssembly(image)
			if err != nil {
				t.Fatal(err)
			}
			if err := dst.Synchronize(); err != nil {
				t.Fatal(err)
			}
			dst.RestoreWorkerRestingContact(h.Bodies[1], 0, h.Bodies[0], 0)
			for tick := uint64(1); tick <= 3; tick++ {
				frame := step(t, dst, tick)
				if len(frame.Events) == 0 {
					t.Fatal("lost sleeping contact")
				}
				for i, event := range frame.Events {
					want := p.Stay
					if tick == 1 && i == 0 {
						want = p.Enter // Worker history converts the first local Enter to Stay.
					}
					if event.Phase != want || event.Pair.A != h.Colliders[0] || event.Pair.B != h.Colliders[1] ||
						event.Pair.Kind != p.SolidContact || event.Force != (p.Vec3{}) {
						t.Fatal("invalid sleeping contact", event)
					}
				}
				if state, err := dst.Body(h.Bodies[1]); err != nil || state.Awake {
					t.Fatal("rebuilding contact woke the crate", state, err)
				}
			}
			pose := p.Identity()
			pose.Position.Y = 5
			switch change {
			case "separate":
				err = dst.SetPose(h.Bodies[1], pose)
			case "disable":
				err = dst.SetEnabled(h.Bodies[1], false)
			case "wake":
				err = dst.TeleportBody(h.Bodies[1], pose)
			}
			if err != nil {
				t.Fatal(err)
			}
			if events := step(t, dst, 4).Events; len(events) != 1 || events[0].Phase != p.Exit || events[0].Force != (p.Vec3{}) {
				t.Fatal("missing or duplicate separation", events)
			}
			if events := step(t, dst, 5).Events; len(events) != 0 {
				t.Fatal("stale contact", events)
			}
		})
	}
}

func TestAssemblyCycleImportRollbackAndSharedShapes(t *testing.T) {
	src, dst := motionWorld(t), motionWorld(t)
	shape, err := src.CreateShape(p.ShapeDesc{Kind: p.Sphere, Radius: .15})
	if err != nil {
		t.Fatal(err)
	}
	var roots []p.BodyHandle
	for i := range 3 {
		d := p.DefaultBody(p.FreeDynamic)
		d.Mass, d.Pose.Position.X = 3, float32(i)
		d.LinearVelocity.Z = 2
		h, err := src.CreateBody(d)
		if err != nil {
			t.Fatal(err)
		}
		c := p.DefaultCollider(h, shape)
		c.Material.Friction = .25
		if _, err := src.CreateCollider(c); err != nil {
			t.Fatal(err)
		}
		roots = append(roots, h)
	}
	for i := range roots {
		j := p.JointDesc{Kind: p.Distance, A: roots[i], B: roots[(i+1)%3], FrameA: p.Identity(), FrameB: p.Identity(), Length: 1, Drive: true, Speed: .25, MaxForce: 2}
		if i == 2 {
			j.Length = 2
		}
		if _, err = src.CreateJoint(j); err != nil {
			t.Fatal(err)
		}
	}
	if err = src.ApplyForce(roots[1], p.Vec3{X: 3}, p.Vec3{Z: 2}); err != nil {
		t.Fatal(err)
	}
	if err = src.ApplyTorque(roots[0], p.Vec3{Y: 4}); err != nil {
		t.Fatal(err)
	}
	if err = src.Synchronize(); err != nil {
		t.Fatal(err)
	}
	image, from, err := src.CaptureAssembly(roots[1:])
	if err != nil || len(image.Joints) != 3 || len(from.Bodies) != 3 || len(image.Shapes) != 1 || len(from.RetiringShapes) != 0 {
		t.Fatal(image, from, err)
	}
	other, _ := add(t, dst, p.Static, p.Vec3{Y: 10}, p.ShapeDesc{Kind: p.Sphere, Radius: .15})
	image.Joints[2].Description.Kind = 0
	if _, err = dst.ImportAssembly(image); !errors.Is(err, p.ErrInvalid) {
		t.Fatal(err)
	}
	if m := dst.Metrics(); m.Shapes != 1 || m.Bodies != 1 || m.Colliders != 1 || m.Joints != 0 {
		t.Fatal("partial import leaked", m)
	}
	image.Joints[2].Description.Kind = p.Distance
	to, err := dst.ImportAssembly(image)
	if err != nil {
		t.Fatal(err)
	}
	if err = dst.Synchronize(); err != nil {
		t.Fatal(err)
	}
	next, round, err := dst.CaptureAssembly(to.Bodies[:1])
	if err != nil || len(round.Bodies) != 3 || len(round.Colliders) != 3 || len(round.Joints) != 3 ||
		!reflect.DeepEqual(image.Shapes, next.Shapes) || len(round.RetiringShapes) != 1 || round.RetiringShapes[0] != to.Shapes[0] {
		t.Fatal(round, err)
	}
	// Recycled destination handle slots may change traversal order.
	for i, h := range round.Bodies {
		k := slices.Index(to.Bodies, h)
		if k < 0 || !reflect.DeepEqual(next.Bodies[i], image.Bodies[k]) ||
			round.Colliders[i] != to.Colliders[k] || next.Colliders[i].Description != image.Colliders[k].Description {
			t.Fatalf("body or collider %d changed", i)
		}
	}
	for i, h := range round.Joints {
		k := slices.Index(to.Joints, h)
		j := next.Joints[i]
		if k < 0 || j.Description != image.Joints[k].Description ||
			round.Bodies[j.A] != to.Bodies[image.Joints[k].A] || round.Bodies[j.B] != to.Bodies[image.Joints[k].B] {
			t.Fatalf("joint %d changed", i)
		}
	}
	if _, err = dst.Body(from.Bodies[0]); !errors.Is(err, p.ErrStale) {
		t.Fatal("accepted foreign handle")
	}
	step(t, dst, 1)
	for _, h := range to.Bodies {
		if err = dst.DestroyBody(h, p.Teleported); err != nil {
			t.Fatal(err)
		}
	}
	if m := dst.Metrics(); m.Shapes != 1 || m.Bodies != 1 || m.Colliders != 1 || m.Joints != 0 {
		t.Fatal("shared shape leaked", m)
	}
	if _, err = dst.Body(other); err != nil {
		t.Fatal(err)
	}
}

func TestAssemblyPlacementExactExclusions(t *testing.T) {
	w := motionWorld(t)
	s := p.ShapeDesc{Kind: p.Sphere, Radius: .5}
	first, _ := add(t, w, p.FreeDynamic, p.Vec3{}, s)
	second, _ := add(t, w, p.FreeDynamic, p.Vec3{}, s)
	proxy, _ := add(t, w, p.Kinematic, p.Vec3{}, s)
	add(t, w, p.Static, p.Vec3{X: .9}, s)
	for _, test := range []struct {
		exclude   []p.BodyHandle
		tolerance float32
		want      bool
	}{
		{[]p.BodyHandle{second}, .11, false},
		{[]p.BodyHandle{second, proxy}, .09, false},
		{[]p.BodyHandle{second, proxy}, .11, true},
	} {
		clear, err := w.ValidateAssemblyPlacement(first, p.Identity(), test.tolerance, test.exclude)
		if err != nil || clear != test.want {
			t.Fatal(test, clear, err)
		}
	}
}

func TestAssemblySleepingJointFamilies(t *testing.T) {
	for _, kind := range []p.JointKind{p.Weld, p.Distance, p.Hinge, p.Slider, p.Spherical, p.Motor, p.Upright, p.Wheel} {
		w := world(t)
		d := p.DefaultBody(p.FreeDynamic)
		d.Awake = false
		image := p.Assembly{
			Bodies: []p.CheckpointBody{{Description: d}, {Description: d}},
			Joints: []p.AssemblyJoint{{A: 1, B: 0, Description: p.JointDesc{
				Kind: kind, FrameA: p.Identity(), FrameB: p.Identity(), TargetRotation: p.Quat{W: 1},
				Length: 1, Spring: true, Hertz: 5, Damping: .5, Drive: true, Speed: 2, MaxTorque: 5,
				Steering: true, SteeringHertz: 2, SteeringDamping: .4, SteeringAngle: .1, MaxSteeringTorque: 10,
			}}},
		}
		h, err := w.ImportAssembly(image)
		if err != nil {
			t.Fatal(kind, err)
		}
		if err = w.Synchronize(); err != nil {
			t.Fatal(err)
		}
		round, _, err := w.CaptureAssembly(h.Bodies[:1])
		if err != nil || len(round.Joints) != 1 || round.Joints[0] != image.Joints[0] ||
			round.Bodies[0].Description.Awake || round.Bodies[1].Description.Awake {
			t.Fatal(kind, round, err)
		}
		if err = w.DestroyBody(h.Bodies[0], p.Teleported); err != nil {
			t.Fatal(err)
		}
		if component, _, err := w.JointComponent(h.Bodies[1]); err != nil || component != nil {
			t.Fatal("dead adjacency", component, err)
		}
	}
}

func TestAssemblyExternalVelocityAndInvalidCorrection(t *testing.T) {
	w := motionWorld(t)
	im := p.CheckpointBody{Description: p.DefaultBody(p.ExternalPose), ExternalVelocity: p.Vec3{X: 2}, ExternalAngularVelocity: p.Vec3{Y: 3}}
	h, err := w.ImportBody(im, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = w.Synchronize(); err != nil {
		t.Fatal(err)
	}
	before, err := w.Body(h)
	if err != nil || before.LinearVelocity != im.ExternalVelocity || before.AngularVelocity != im.ExternalAngularVelocity {
		t.Fatal(before, err)
	}
	im.Description.Pose.Position.Y = 5
	im.Forces = []p.CheckpointForce{{Point: p.Vec3{X: 5000}}}
	if err = w.CorrectBody(h, im); !errors.Is(err, p.ErrInvalid) {
		t.Fatal(err)
	}
	step(t, w, 1)
	if after, err := w.Body(h); err != nil || after.Pose != before.Pose || after.LinearVelocity != (p.Vec3{}) || after.AngularVelocity != (p.Vec3{}) {
		t.Fatal("external pose moved", after, err)
	}
}

func TestAssemblySupportExcludesDepartingPlatform(t *testing.T) {
	src, dst := world(t), world(t)
	floor := p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 4, Y: .5, Z: 4}}
	add(t, src, p.Static, p.Vec3{Y: -.5}, floor)
	h, _ := capsuleController(t, src, p.Kinematic, p.Vec3{Y: .901})
	if err := src.SetCharacterVelocity(h, p.Vec3{X: 1}); err != nil {
		t.Fatal(err)
	}
	step(t, src, 1)
	before, err := src.Body(h)
	if err != nil || !before.Support.Grounded {
		t.Fatal(before, err)
	}
	image, _, err := src.CaptureAssembly([]p.BodyHandle{h})
	if err != nil {
		t.Fatal(err)
	}
	obsolete, _ := add(t, dst, p.Kinematic, p.Vec3{Y: -.5}, floor)
	handles, err := dst.ImportAssembly(image)
	if err != nil {
		t.Fatal(err)
	}
	next := handles.Bodies[0]
	if err = dst.Synchronize(); err != nil {
		t.Fatal(err)
	}
	exclude := []p.BodyHandle{obsolete}
	if support, err := dst.RefreshAssemblySupport(next, exclude); err != nil || support.Grounded {
		t.Fatal("obsolete support", support, err)
	}
	platform, collider := add(t, dst, p.Kinematic, p.Vec3{Y: -.5}, floor)
	support, err := dst.RefreshAssemblySupport(next, exclude)
	if err != nil || !support.Grounded || support.Body != platform || support.Collider != collider {
		t.Fatal("missing local platform", support, err)
	}
	state, err := dst.Body(next)
	if err != nil || state.Support != support || state.Pose != before.Pose {
		t.Fatal(state, err)
	}
	if cfg, ok, err := dst.CharacterController(next); err != nil || !ok || cfg.Velocity.X != 1 {
		t.Fatal(cfg, ok, err)
	}
}
