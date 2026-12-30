package box3d

import (
	"fmt"
	"math/rand"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func parkingTerrain(t *testing.T, seed int64, sleep, continuous bool) (*World, *rand.Rand) {
	t.Helper()
	cfg := p.DefaultConfig()
	cfg.TickRate, cfg.AllowSleep, cfg.Continuous = 50, sleep, continuous
	w, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	r := rand.New(rand.NewSource(seed))
	ground := p.ShapeDesc{Kind: p.TriangleMesh}
	const n = 24
	for i := range n + 1 {
		for j := range n + 1 {
			ground.Vertices = append(ground.Vertices, p.Vec3{
				X: float32(i-n/2) * 1.5, Y: float32(r.Float64()) * .2, Z: float32(j-n/2) * 1.5,
			})
		}
	}
	for i := range n {
		for j := range n {
			a := uint32(i*(n+1) + j)
			ground.Indices = append(ground.Indices, a, a+1, a+n+1, a+n+1, a+1, a+n+2)
		}
	}
	parkingBody(t, w, p.Static, 0, ground)
	return w, r
}

func parkingBody(t *testing.T, w *World, mode p.MotionMode, y float32, shape p.ShapeDesc) p.BodyHandle {
	t.Helper()
	d := p.DefaultBody(mode)
	d.Pose.Position.Y = y
	h, err := w.CreateBody(d)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := w.CreateShape(shape)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.CreateCollider(p.DefaultCollider(h, sh)); err != nil {
		t.Fatal(err)
	}
	return h
}

func parkingStep(t *testing.T, w *World) []p.ContactEvent {
	t.Helper()
	f, err := w.Simulate(p.Frame{ID: w.lastFrame + 1, Delta: .02})
	if err != nil {
		t.Fatalf("frame %d: %v", w.lastFrame+1, err)
	}
	if err = w.Accept(f.ID); err != nil {
		t.Fatal(err)
	}
	return f.Events
}

func parkBody(t *testing.T, w *World, h p.BodyHandle) p.AssemblyHandles {
	t.Helper()
	_, hs, err := w.CaptureAssembly([]p.BodyHandle{h})
	if err != nil {
		t.Fatal(err)
	}
	if err = w.ParkAssembly(hs); err != nil {
		t.Fatal(err)
	}
	return hs
}

func TestParkMeshSupport(t *testing.T) {
	for _, continuous := range []bool{false, true} {
		for _, sleep := range []bool{false, true} {
			for _, seed := range []int64{0, 1, 4, 13} {
				t.Run(fmt.Sprintf("continuous=%t/sleep=%t/seed=%d", continuous, sleep, seed), func(t *testing.T) {
					w, r := parkingTerrain(t, seed, sleep, continuous)
					h := parkingBody(t, w, p.FreeDynamic, .8, p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: .5, Y: .5, Z: .5}})
					for range 200 {
						parkingStep(t, w)
					}
					if w.bodies[h].committed.Awake == sleep || len(w.tracker.Current()) != 1 {
						t.Fatal("missing initial support or wrong sleep state")
					}
					hs := parkBody(t, w, h)
					for range 3 {
						events := parkingStep(t, w)
						if len(events) == 0 {
							t.Fatal("missing parked contact")
						}
						for _, e := range events {
							if e.Phase != p.Stay || e.Force != (p.Vec3{}) {
								t.Fatalf("park changed support: %+v", e)
							}
						}
					}
					if err := w.ResumeAssembly(hs); err != nil {
						t.Fatal(err)
					}
					if sleep {
						for _, e := range parkingStep(t, w) {
							if e.Phase != p.Stay || e.Force != (p.Vec3{}) {
								t.Fatalf("sleeping return changed support: %+v", e)
							}
						}
					}
					if err := w.SetVelocity(h, p.Vec3{X: 3, Z: float32(r.Float64()*4 - 2)}, p.Vec3{}); err != nil {
						t.Fatal(err)
					}
					for range 100 {
						parkingStep(t, w)
					}
					if len(w.policyContacts) != 0 {
						t.Fatal("solver did not regain the contact")
					}
				})
			}
		}
	}
}

func TestParkUnderDynamicBody(t *testing.T) {
	w, r := parkingTerrain(t, 4, true, true)
	shape := p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: .5, Y: .5, Z: .5}}
	lower := parkingBody(t, w, p.FreeDynamic, 1, shape)
	upper := parkingBody(t, w, p.FreeDynamic, 2.1, shape)
	for range 60 {
		parkingStep(t, w)
	}
	parkBody(t, w, lower)
	pair := p.ContactPair{A: w.bodies[lower].colliders[0], B: w.bodies[upper].colliders[0], Kind: p.SolidContact}
	if _, ok := w.policyContacts[pair]; !ok {
		t.Fatal("fixture has no stacked contact")
	}
	for i := range 25 {
		if i%12 == 0 {
			velocity := func() p.Vec3 { return p.Vec3{X: r.Float32()*4 - 2, Z: r.Float32()*4 - 2} }
			if err := w.SetVelocity(upper, velocity(), velocity()); err != nil {
				t.Fatal(err)
			}
		}
		parkingStep(t, w)
	}
	if _, ok := w.policyContacts[pair]; ok {
		t.Fatal("dynamic contact still being replayed")
	}
}

// The first parked frame used to exhaust the rotational interval budget
// while the platform rose and tilted into the stationary box.
func TestParkOnRotatingPlatform(t *testing.T) {
	w, err := New(p.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	deck, err := w.CreateBody(p.DefaultBody(p.Kinematic))
	if err != nil {
		t.Fatal(err)
	}
	shape, err := w.CreateShape(p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 5, Y: 1, Z: 5}})
	if err != nil {
		t.Fatal(err)
	}
	c := p.DefaultCollider(deck, shape)
	c.LocalPose.Position.Y = -1
	if _, err = w.CreateCollider(c); err != nil {
		t.Fatal(err)
	}
	box := parkingBody(t, w, p.FreeDynamic, .8, p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: .5, Y: .5, Z: .5}})
	pose := p.Identity()
	pose.Position = p.Vec3{X: .41864115, Y: .8}
	if err = w.SetPose(box, pose); err != nil {
		t.Fatal(err)
	}
	for range 60 {
		parkingStep(t, w)
	}
	speed := float32(1.9107636)
	if err = w.SetVelocity(deck, p.Vec3{X: speed, Y: .2 * speed}, p.Vec3{X: .1 * speed, Y: speed, Z: .1 * speed}); err != nil {
		t.Fatal(err)
	}
	parkingStep(t, w)
	if len(w.tracker.Current()) != 1 {
		t.Fatal("missing initial support")
	}
	hs := parkBody(t, w, box)
	for range 25 {
		events := parkingStep(t, w)
		if len(events) == 0 {
			t.Fatal("lost rotating platform")
		}
		for _, e := range events {
			if e.Phase != p.Stay || e.Force != (p.Vec3{}) {
				t.Fatalf("unexpected support event: %+v", e)
			}
		}
	}
	if err = w.ResumeAssembly(hs); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		parkingStep(t, w)
	}
}

// A sliding triangle edge can pass too close to the round end of a
// capsule to resolve a fractional contact time in float32.
func TestParkCapsuleOnSlidingMesh(t *testing.T) {
	for _, seed := range []int64{8, 24, 32, 42} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			cfg := p.DefaultConfig()
			cfg.TickRate = 50
			w, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			r := rand.New(rand.NewSource(seed))
			mesh := p.ShapeDesc{Kind: p.TriangleMesh}
			for i := range 9 {
				for j := range 9 {
					mesh.Vertices = append(mesh.Vertices, p.Vec3{X: float32(i-4) * 1.5, Y: r.Float32() * .1, Z: float32(j-4) * 1.5})
				}
			}
			for i := range 8 {
				for j := range 8 {
					a := uint32(i*9 + j)
					mesh.Indices = append(mesh.Indices, a, a+1, a+9, a+9, a+1, a+10)
				}
			}
			deck := parkingBody(t, w, p.Kinematic, 0, mesh)
			h := parkingBody(t, w, p.FreeDynamic, .45, p.ShapeDesc{Kind: p.Capsule, PointA: p.Vec3{X: -.5}, PointB: p.Vec3{X: .5}, Radius: .3})
			pose := p.Identity()
			pose.Position = p.Vec3{X: r.Float32()*2 + .5, Y: .45, Z: r.Float32()*4 - 2}
			if err = w.SetPose(h, pose); err != nil {
				t.Fatal(err)
			}
			for range 60 {
				parkingStep(t, w)
			}
			v := p.Vec3{X: 6 * (r.Float32() + .5), Z: 6 * (r.Float32() - .5)}
			if err = w.SetVelocity(deck, v, p.Vec3{}); err != nil {
				t.Fatal(err)
			}
			parkingStep(t, w)
			if len(w.tracker.Current()) != 1 {
				t.Fatal("missing initial support")
			}
			parkBody(t, w, h)
			var separated, reentered bool
			for range 25 {
				for _, e := range parkingStep(t, w) {
					if e.Force != (p.Vec3{}) {
						t.Fatal("artificial force", e)
					}
					if e.Phase == p.Exit {
						separated = true
					}
					if separated && e.Phase == p.Enter {
						reentered = true
					}
				}
			}
			// In this scene the failed sweep spans the return to contact.
			// Discarding the sample would miss the first confirmed overlap.
			if seed == 8 && !reentered {
				t.Fatal("lost contact with the sliding mesh")
			}
		})
	}
}

func TestParkStackOnMesh(t *testing.T) {
	for _, seed := range []int64{3, 4, 8, 13} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			w, _ := parkingTerrain(t, seed, true, true)
			shape := p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: .5, Y: .5, Z: .5}}
			lower := parkingBody(t, w, p.FreeDynamic, .8, shape)
			upper := parkingBody(t, w, p.FreeDynamic, 1.9, shape)
			pose := p.Identity()
			pose.Position = p.Vec3{X: .1, Y: 1.9}
			if err := w.SetPose(upper, pose); err != nil {
				t.Fatal(err)
			}
			for range 200 {
				parkingStep(t, w)
			}
			if len(w.tracker.Current()) != 2 {
				t.Fatal("missing initial stack contacts")
			}
			hs := parkBody(t, w, lower)
			for i := range 5 {
				if i == 2 {
					if err := w.ResumeAssembly(hs); err != nil {
						t.Fatal(err)
					}
				}
				for _, e := range parkingStep(t, w) {
					if e.Phase != p.Stay {
						t.Fatalf("frame %d: unexpected transition %+v", i, e)
					}
				}
				if len(w.tracker.Current()) != 2 {
					t.Fatal("lost stacked contact")
				}
			}
		})
	}
}

func TestParkSupportChanges(t *testing.T) {
	for _, edit := range []string{"move", "resize", "separate"} {
		t.Run(edit, func(t *testing.T) {
			cfg := p.DefaultConfig()
			cfg.Gravity = p.Vec3{}
			w, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			shape := p.ShapeDesc{Kind: p.Sphere, Radius: .5}
			base := parkingBody(t, w, p.Static, 0, shape)
			top := parkingBody(t, w, p.FreeDynamic, 1, shape)
			parkingStep(t, w)
			if len(w.tracker.Current()) != 1 {
				t.Fatal("missing initial support")
			}
			hs := parkBody(t, w, top)
			parkingStep(t, w)
			switch edit {
			case "move":
				pose := p.Identity()
				pose.Position.Y = -1
				err = w.SetPose(base, pose)
			case "resize":
				sh, e := w.CreateShape(p.ShapeDesc{Kind: p.Sphere, Radius: .25})
				if e != nil {
					t.Fatal(e)
				}
				err = w.SetColliderShape(w.bodies[base].colliders[0], sh, p.Identity())
			case "separate":
				if err = w.ResumeAssembly(hs); err != nil {
					t.Fatal(err)
				}
				err = w.SetVelocity(top, p.Vec3{Y: .1}, p.Vec3{})
			}
			if err != nil {
				t.Fatal(err)
			}
			events := parkingStep(t, w)
			// A solver sample can still report the initial tangent on release.
			for len(events) != 0 && events[0].Phase == p.Stay {
				events = events[1:]
			}
			if len(events) != 1 || events[0].Phase != p.Exit || events[0].Force != (p.Vec3{}) {
				t.Fatalf("real separation must exit once: %+v", events)
			}
		})
	}
}

func TestParkRejectKeepsAcceptedContacts(t *testing.T) {
	w, _ := parkingTerrain(t, 4, false, true)
	h := parkingBody(t, w, p.FreeDynamic, .8, p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: .5, Y: .5, Z: .5}})
	for range 60 {
		parkingStep(t, w)
	}
	hs := parkBody(t, w, h)
	parkingStep(t, w)
	if err := w.ResumeAssembly(hs); err != nil {
		t.Fatal(err)
	}
	f, err := w.Simulate(p.Frame{ID: w.lastFrame + 1, Delta: .02})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.pendingPolicy) != 0 || len(w.policyContacts) != 1 {
		t.Fatal("solver handback should be private until acceptance")
	}
	if err = w.Reject(f.ID, p.ErrInvalid); err != nil {
		t.Fatal(err)
	}
	if len(w.policyContacts) != 1 {
		t.Fatal("published rejected contact handback")
	}
	events, err := w.CloseWithEvents()
	if err != nil || len(events) != 1 || events[0].Reason != p.Shutdown || events[0].Phase != p.Exit {
		t.Fatal(events, err)
	}
}
