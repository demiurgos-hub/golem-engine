package golem

import (
	"errors"
	"slices"
	"strings"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// Keep the root module independent of Box3D's newer Go toolchain. This
// adapter makes failures at individual Worker transaction boundaries explicit.
type workerAssemblyWorld struct {
	*physicsTestWorld
	next                        uint32
	jointed                     []p.BodyHandle
	componentErr                error
	landing                     func(p.BodyHandle, float32, []p.BodyHandle) bool
	projectionError             error
	parkErr, resumeErr, syncErr error
	dirty                       bool
}

func (w *workerAssemblyWorld) ParkAssembly(p.AssemblyHandles) error {
	w.dirty = w.parkErr == nil
	return w.parkErr
}
func (w *workerAssemblyWorld) Synchronize() error {
	if w.dirty && w.syncErr != nil {
		return w.syncErr
	}
	w.dirty = false
	return w.physicsTestWorld.Synchronize()
}
func (w *workerAssemblyWorld) ResumeAssembly(p.AssemblyHandles) error {
	w.dirty = true
	return w.resumeErr
}

type oldControllerAssemblyWorld struct {
	*workerAssemblyWorld
	p.CharacterControllerReader
}

func (w *workerAssemblyWorld) ValidatePlacement(h p.BodyHandle, pose p.Pose, tolerance float32) (bool, error) {
	return w.physicsTestWorld.ValidatePlacement(h, pose, tolerance)
}

func (w *workerAssemblyWorld) ValidateAssemblyPlacement(h p.BodyHandle, _ p.Pose, tolerance float32, exclude []p.BodyHandle) (bool, error) {
	return w.landing == nil || w.landing(h, tolerance, exclude), nil
}

func (w *workerAssemblyWorld) JointComponent(p.BodyHandle) ([]p.BodyHandle, bool, error) {
	return w.jointed, false, w.componentErr
}

func (w *workerAssemblyWorld) CaptureReplica(h p.BodyHandle) (p.CheckpointBody, []p.CheckpointCollider, []p.ShapeDesc, error) {
	if w.projectionError != nil {
		return p.CheckpointBody{}, nil, nil, w.projectionError
	}
	state, err := w.Body(h)
	d := p.DefaultBody(state.Mode)
	d.Pose, d.Owner = state.Pose, state.Owner
	return p.CheckpointBody{Description: d}, nil, nil, err
}

func (w *workerAssemblyWorld) CaptureAssembly(roots []p.BodyHandle) (p.Assembly, p.AssemblyHandles, error) {
	var image p.Assembly
	for _, h := range roots {
		body, _, _, err := w.CaptureReplica(h)
		if err != nil {
			return p.Assembly{}, p.AssemblyHandles{}, err
		}
		image.Bodies = append(image.Bodies, body)
	}
	return image, p.AssemblyHandles{Bodies: slices.Clone(roots)}, nil
}

func (w *workerAssemblyWorld) ImportAssembly(image p.Assembly) (p.AssemblyHandles, error) {
	var out p.AssemblyHandles
	for _, b := range image.Bodies {
		w.next++
		h := p.BodyHandle{World: 2, Index: w.next, Generation: 1}
		d := b.Description
		w.bodies[h] = p.BodyState{Handle: h, Owner: d.Owner, Mode: d.Mode, Pose: d.Pose, Anchor: d.Pose.Compose(d.Anchor), Enabled: d.Enabled, Awake: d.Awake}
		out.Bodies = append(out.Bodies, h)
	}
	return out, nil
}

func (w *workerAssemblyWorld) ImportBody(body p.CheckpointBody, _ []p.CheckpointCollider, _ []p.ShapeDesc) (p.BodyHandle, error) {
	if w.projectionError != nil {
		return p.BodyHandle{}, w.projectionError
	}
	handles, err := w.ImportAssembly(p.Assembly{Bodies: []p.CheckpointBody{body}})
	return handles.Bodies[0], err
}

func (w *workerAssemblyWorld) CorrectBody(h p.BodyHandle, body p.CheckpointBody) error {
	if w.projectionError != nil {
		return w.projectionError
	}
	return w.SetPose(h, body.Description.Pose)
}

func workerAssemblyFixture(t *testing.T) (*workerTransfer, *workerAssemblyWorld, *workerAssemblyWorld) {
	t.Helper()
	workers := testWorkers(t)
	makeWorld := func(worker *Worker) *workerAssemblyWorld {
		w := &workerAssemblyWorld{physicsTestWorld: &physicsTestWorld{bodies: make(map[p.BodyHandle]p.BodyState)}}
		if err := worker.SetPhysicsWorld(w); err != nil {
			t.Fatal(err)
		}
		return w
	}
	tx := &workerTransfer{src: workers[0], dst: workers[1], lead: 1, transform: p.Identity(), exclude: map[int64]bool{1: true, 2: true}}
	src, dst := makeWorld(tx.src), makeWorld(tx.dst)
	for id := int64(1); id <= 2; id++ {
		e := &navigationTestEntity{id: id}
		e.SetPosition3D(-60+float32(id), 0, 0)
		if err := tx.src.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		physicsTestAttach(t, tx.src.Server, src.physicsTestWorld, id, p.ScriptedAction, PhysicsAttachmentConfig{Placement: PhysicsPlacementPolicy{MaxPenetration: float32(id)}})
		pose, ok, err := transfer3D.pose(tx.src, id)
		if !ok || err != nil {
			t.Fatal(ok, err)
		}
		tx.members = append(tx.members, transferMember{id: id, entity: e, from: pose, to: pose})
	}
	return tx, src, dst
}

func TestWorkerPhysicsIndividualGroupGuards(t *testing.T) {
	for _, worker := range []*Worker{NewServer(ServerConfig{}).Worker(), testWorkers(t)[0]} {
		world := &workerAssemblyWorld{physicsTestWorld: &physicsTestWorld{}}
		if err := worker.SetPhysicsWorld(world); err != nil {
			t.Fatal(err)
		}
		for _, id := range []int64{1, 2} {
			if err := worker.CreateEntity(&navigationTestEntity{id: id}); err != nil {
				t.Fatal(err)
			}
			h := physicsTestAttach(t, worker.Server, world.physicsTestWorld, id, p.FreeDynamic, PhysicsAttachmentConfig{})
			world.jointed = append(world.jointed, h)
		}
		target := p.Identity()
		target.Position.X = 7
		blocked := func(want error) {
			t.Helper()
			if err := worker.TeleportPhysicsWithPolicy(2, target, PhysicsPlacementPolicy{}); !errors.Is(err, want) {
				t.Fatalf("teleport: %v, want %v", err, want)
			}
			if err := worker.DetachPhysics(2); !errors.Is(err, want) {
				t.Fatalf("detach: %v, want %v", err, want)
			}
			if len(world.destroyed) != 0 {
				t.Fatal("destroyed a grouped body")
			}
		}
		if worker.Partitioned() {
			blocked(ErrAuthorityGroup)
		} else if err := worker.TeleportPhysics(2, target); err != nil {
			t.Fatal("ordinary part reset", err)
		}
		groupPeople(t, worker, 3)
		if err := worker.SetAuthorityGroup(1, 3); err != nil {
			t.Fatal(err)
		}
		blocked(ErrAuthorityGroup) // Only the joint links body 2 to the explicit group.
		world.componentErr = p.ErrUnsupported
		blocked(p.ErrUnsupported)
		world.componentErr = nil
		worker.DeleteEntity(2)
		if len(world.destroyed) != 1 {
			t.Fatal("group guard blocked lifetime cleanup")
		}
	}
}

func TestWorkerPhysicsQueuedDetachRechecksMembership(t *testing.T) {
	tx, src, _ := workerAssemblyFixture(t)
	w := tx.src
	w.physics.dispatching = true
	err := w.DetachPhysics(1)
	w.physics.dispatching = false
	if err != nil {
		t.Fatal(err)
	}
	if err := w.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	w.tick++
	if err := w.physics.drain(); err != nil || len(src.destroyed) != 0 {
		t.Fatal("stale detach split group or faulted the worker", err, src.destroyed)
	}
	if err := w.RemoveAuthorityGroup(1); err != nil {
		t.Fatal(err)
	}
	if err := w.DetachPhysics(1); err != nil || len(src.destroyed) != 1 {
		t.Fatal("independent body should detach", err)
	}
}

func TestWorkerPhysicsAssemblyAdmissionAndRollback(t *testing.T) {
	tx, src, dst := workerAssemblyFixture(t)
	proxy := p.BodyHandle{World: 2, Index: 42, Generation: 1}
	tx.dst.replicas[1] = &replica{local: localBody{handle: proxy, source: &physicalCopy{body: &bodyImage{}}}}
	dst.bodies[proxy] = p.BodyState{Handle: proxy}
	calls := 0
	dst.landing = func(h p.BodyHandle, tolerance float32, exclude []p.BodyHandle) bool {
		calls++
		if len(exclude) != 3 || !slices.Contains(exclude, h) || !slices.Contains(exclude, proxy) || tolerance != float32(calls) {
			t.Fatal(h, tolerance, exclude)
		}
		return calls == 1
	}
	if _, err := transfer3D.prepare(tx); err == nil || calls != 2 {
		t.Fatal("expected second landing to reject", err)
	}
	unchanged := func() {
		t.Helper()
		if len(src.destroyed) != 0 || len(dst.bodies) != 1 || dst.bodies[proxy].Handle != proxy || len(tx.src.physics.agents) != 2 || len(tx.dst.physics.agents) != 0 {
			t.Fatal("partial transfer", src.destroyed, dst.bodies)
		}
	}
	unchanged()
	dst.landing = nil
	stage, err := transfer3D.prepare(tx)
	if err != nil {
		t.Fatal(err)
	}
	tx.dst.physics.pendingDeletes = map[int64]uint64{2: 1}
	if err = stage.validate(); !errors.Is(err, p.ErrBusy) {
		t.Fatal(err)
	}
	if err = stage.rollback(); err != nil {
		t.Fatal(err)
	}
	unchanged()
	tx.dst.physics.pendingDeletes = nil
	tx.dst = tx.src.gateway.workers[2]
	if _, err = transfer3D.prepare(tx); !errors.Is(err, p.ErrUnsupported) {
		t.Fatal("missing destination physics accepted", err)
	}
}

func TestWorkerPhysicsHelperPlacement(t *testing.T) {
	tx, src, dst := workerAssemblyFixture(t)
	var roots []p.BodyHandle
	members := make(map[p.BodyHandle]transferMember)
	for _, m := range tx.members {
		a := tx.src.physics.agents[m.id]
		a.config.Placement.MaxPenetration = float32(m.id) * .05
		roots = append(roots, a.body)
		members[a.body] = m
	}
	image, from, err := src.CaptureAssembly(roots)
	if err != nil {
		t.Fatal(err)
	}
	wheel := p.BodyHandle{World: 1, Index: 3, Generation: 1}
	image.Bodies = append(image.Bodies, p.CheckpointBody{Description: p.DefaultBody(p.FreeDynamic)})
	from.Bodies = append(from.Bodies, wheel)
	image.Joints = []p.AssemblyJoint{{A: 0, B: 2}}
	check := func(want []float32, clear bool) {
		t.Helper()
		to, err := dst.ImportAssembly(image)
		if err != nil {
			t.Fatal(err)
		}
		to.Joints = make([]p.JointHandle, len(image.Joints))
		stage := physicsAssemblyStage{tx: tx, from: from, to: to, payload: &assemblyImage{agents: tx.src.physics.agents}}
		var got []float32
		dst.landing = func(h p.BodyHandle, tolerance float32, _ []p.BodyHandle) bool {
			got = append(got, tolerance)
			return h != to.Bodies[2] || tolerance >= .0125
		}
		if err := stage.admit(dst, image, members); (err == nil) != clear || !slices.Equal(got, want) {
			t.Fatalf("admission %v, allowances %v, want clear=%t allowances %v", err, got, clear, want)
		}
		if err := stage.rollback(); err != nil {
			t.Fatal(err)
		}
	}
	check([]float32{.05, .1, .05}, true)
	image.Joints = append(image.Joints, p.AssemblyJoint{A: 2, B: 1})
	check([]float32{.05, .1, .1}, true)
	tx.teleport = true
	check([]float32{0, 0, 0}, false)
	tx.placement.MaxPenetration = .025
	check([]float32{.025, .025, .025}, true)
}

func TestWorkerPhysicsAssemblyTeleportActivation(t *testing.T) {
	for _, attached := range []bool{false, true} {
		for _, mode := range []p.MotionMode{p.FreeDynamic, p.Kinematic, p.Static} {
			for _, enabled := range []bool{false, true} {
				record := p.CheckpointBody{Description: p.DefaultBody(mode)}
				record.Description.Awake, record.Description.Enabled = false, enabled
				transformAssemblyBody(&record, p.Identity(), p.Identity(), attached)
				if record.Description.Awake != (enabled && mode != p.Static) {
					t.Fatal("wrong activation after teleport", attached, record)
				}
			}
		}
	}
}

func TestWorkerPhysicsAssemblyTimedIntent(t *testing.T) {
	tx, src, dst := workerAssemblyFixture(t)
	goal := tx.members[0].from
	goal.Position.X += 3
	old, err := tx.src.StartPhysicsTrajectory(1, PhysicsTrajectory{
		Segments: []PhysicsTrajectorySegment{{Target: goal, Duration: 1}}, Min: p.Vec3{X: -100}, Max: p.Vec3{},
	})
	if err != nil {
		t.Fatal(err)
	}
	prior := tx.src.physics.trajectories[1]
	prior.state.Elapsed = .25
	if err := tx.src.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	// Cross from the original pose using an ordinary move, preserving motion.
	for _, k := range tx.members {
		b := tx.src.physics.agents[k.id].body
		state := src.bodies[b]
		state.Pose.Position.X += 50
		state.Anchor.Position.X += 50
		src.bodies[b] = state
		k.entity.(*navigationTestEntity).SetPosition3D(state.Anchor.Position.X, 0, 0)
	}
	tx.src.offerCrossing(1, tx.dst.id)
	tx.src.publishDepartures()
	if tx.dst.physics.trajectories[1] != nil || len(src.destroyed) != 0 {
		t.Fatal("suspension destroyed parked bodies or published motion")
	}
	tx.dst.drainArrivals(50000000)
	tx.src.settleEntities(false)
	next := tx.dst.physics.trajectories[1]
	if len(dst.bodies) != 2 || len(src.bodies) != 0 || tx.src.physics.trajectories[1] != nil ||
		!next.active() || next.state.Elapsed != .25 || next.state.Token.Body == old.Body ||
		!errors.Is(tx.dst.CancelPhysicsTrajectory(old), p.ErrStale) {
		t.Fatal("did not preserve trajectory with a fresh token", next)
	}
	prior.request.Segments[0].Duration = 10
	if next.request.Segments[0].Duration != 1 {
		t.Fatal("trajectory aliases source")
	}
}

type replicaHandleWorld struct {
	*workerAssemblyWorld
	handles p.AssemblyHandles
}

func (w *replicaHandleWorld) CaptureAssembly(roots []p.BodyHandle) (p.Assembly, p.AssemblyHandles, error) {
	if !slices.Equal(roots, w.handles.Bodies) {
		return p.Assembly{}, p.AssemblyHandles{}, p.ErrInvalid
	}
	return p.Assembly{}, w.handles, nil
}

func TestWorkerPhysicsReplicaRetirement(t *testing.T) {
	tx, _, dst := workerAssemblyFixture(t)
	w := tx.dst
	sample, err := tx.src.capture(tx.members[0].entity, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &replica{sample: sample}
	if err := w.correctBody(r); err != nil {
		t.Fatal(err)
	}
	body := r.local.handle
	collider := p.ColliderHandle{World: body.World, Index: 2, Generation: 1}
	private := p.ShapeHandle{World: body.World, Index: 3, Generation: 1}
	shared := p.ShapeHandle{World: body.World, Index: 4, Generation: 1}
	w.physics.world = &replicaHandleWorld{dst, p.AssemblyHandles{
		Bodies: []p.BodyHandle{body}, Colliders: []p.ColliderHandle{collider},
		Shapes: []p.ShapeHandle{private, shared}, RetiringShapes: []p.ShapeHandle{private},
	}}
	stale := func(h p.Handle) error { return &p.StaleHandleError{Handle: h} }
	epoch := w.physics.retireEpoch
	if err := w.QueuePhysicsCommand(func(world p.World) error {
		_, err := world.Body(body)
		return errors.Join(err, stale(p.Handle(collider)), stale(p.Handle(private)))
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.removeCopy(1, r); err != nil {
		t.Fatal(err)
	}
	if w.physics.retiredBefore(stale(p.Handle(shared)), epoch) ||
		w.physics.retiredBefore(errors.Join(stale(p.Handle(body)), p.ErrInvalid), epoch) ||
		w.physics.retiredBefore(stale(p.Handle(body)), w.physics.retireEpoch) {
		t.Fatal("replica retirement hid an unrelated or later error")
	}
	w.tick++
	if err := w.physics.drain(); err != nil || len(w.physics.retired) != 0 {
		t.Fatal("stale replica command faulted or leaked handles", err)
	}
}

func TestWorkerPhysicsProjectionErrors(t *testing.T) {
	tx, src, dst := workerAssemblyFixture(t)
	e := tx.members[0].entity
	src.projectionError = p.ErrUnsupported
	if sample, err := tx.src.capture(e, 1, nil); err != nil || sample.physical != nil {
		t.Fatal(sample, err)
	}
	src.projectionError = p.ErrFaulted
	if _, err := tx.src.capture(e, 1, nil); !errors.Is(err, p.ErrFaulted) {
		t.Fatal("world fault hidden", err)
	}
	src.projectionError = nil
	sample, err := tx.src.capture(e, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &replica{sample: sample}
	dst.projectionError = p.ErrUnsupported
	if err := tx.dst.correctBody(r); err != nil || r.local.source != nil || !r.local.projectionFailed {
		t.Fatal(r.local, err)
	}
	dst.projectionError = nil
	if err := tx.dst.correctBody(r); err != nil || r.local.source == nil || r.local.projectionFailed {
		t.Fatal(r.local, err)
	}
	dst.projectionError = p.ErrInvalid
	if err := tx.dst.correctBody(r); err != nil || r.local.source != nil || len(dst.bodies) != 0 {
		t.Fatal(r.local, err)
	}
	dst.projectionError = p.ErrFaulted
	if err := tx.dst.correctBody(r); !errors.Is(err, p.ErrFaulted) {
		t.Fatal(err)
	}
	legacy := &physicsTestWorld{}
	if err := NewServer(ServerConfig{}).SetPhysicsWorld(legacy); err != nil {
		t.Fatal(err)
	}
	if err := tx.src.validateBackend(legacy); !errors.Is(err, p.ErrUnsupported) || !strings.Contains(err.Error(), "AssemblyWorld") || !strings.Contains(err.Error(), "Worker 0") {
		t.Fatal(err)
	}
	if err := tx.src.validateBackend(&oldControllerAssemblyWorld{workerAssemblyWorld: src}); !errors.Is(err, p.ErrUnsupported) || !strings.Contains(err.Error(), "RefreshAssemblySupport") {
		t.Fatal(err)
	}
}

func TestMigrationRestoreFault(t *testing.T) {
	for _, stage := range []string{"resume", "sync", "return"} {
		t.Run(stage, func(t *testing.T) {
			tx, src, _ := workerAssemblyFixture(t)
			a, b := tx.src, tx.dst
			fault := errors.New("migration " + stage)
			if stage == "resume" {
				src.resumeErr = fault
			}
			if stage == "sync" {
				src.syncErr = fault
			}
			b.AdmitTransfer(func(int64, Point) error { return ErrWorkerBusy })
			calls := 0
			a.OnTransferReturn(func(Entity, WorkerID, error) {
				calls++
				if src.dirty {
					t.Error("unsynchronized return")
				}
			})
			result := a.Teleport(1, TeleportTarget{})
			a.publishDepartures()
			if stage != "sync" && src.dirty {
				t.Fatal("unsynchronized parking")
			}
			b.drainArrivals(50000000)
			a.settleEntities(false)
			err := <-result
			if stage == "return" {
				if !errors.Is(err, ErrWorkerBusy) || calls != 1 || a.fault != nil {
					t.Fatal(err, calls, a.fault)
				}
				return
			}
			if !errors.Is(err, fault) || calls != 0 || !errors.Is(a.physics.fault, fault) || !errors.Is(a.step(.02, 20000000), fault) {
				t.Fatal(err, calls, a.fault)
			}
			if _, err := a.gateway.root.CaptureSnapshot("test"); !errors.Is(err, fault) {
				t.Fatal("unsafe snapshot", err)
			}
		})
	}
}

func TestMigrationResumeFailureReleasesNavigation(t *testing.T) {
	tx, src, _ := workerAssemblyFixture(t)
	a, b := tx.src, tx.dst
	backend := &navigationTestBackend{revision: 1}
	if err := a.SetSurfaceNavigation(backend, NavigationConfig{}); err != nil {
		t.Fatal(err)
	}
	view := &navigationTestView{backend: backend}
	a.navigation.addAgent(1, transferNavConfig)
	a.navigation.agents[1].view = view
	path := &NavAgent{srv: a.Server}
	a.paths[1] = path
	src.resumeErr = errors.New("resume failure")
	b.AdmitTransfer(func(int64, Point) error { return ErrWorkerBusy })
	done := a.Teleport(1, TeleportTarget{})
	a.publishDepartures()
	b.drainArrivals(50000000)
	a.settleEntities(false)
	if err := <-done; !errors.Is(err, src.resumeErr) || !view.released.Load() || path.srv != a.Server || a.paths[1] != path {
		t.Fatal("incomplete cleanup", err, view.released.Load(), path.srv == a.Server)
	}
}

type dirtyProjectionWorld struct{ *workerAssemblyWorld }

func (w *dirtyProjectionWorld) ImportBody(body p.CheckpointBody, colliders []p.CheckpointCollider, shapes []p.ShapeDesc) (p.BodyHandle, error) {
	h, err := w.workerAssemblyWorld.ImportBody(body, colliders, shapes)
	w.dirty = err == nil
	return h, err
}

func TestMigrationProjectionBatchesReadyForQueries(t *testing.T) {
	tx, src, dst := workerAssemblyFixture(t)
	a, b := tx.src, tx.dst
	a.physics.world = &dirtyProjectionWorld{src}
	b.physics.world = &dirtyProjectionWorld{dst}
	seed, err := a.capture(tx.members[1].entity, a.AuthorityGeneration(2), nil)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	b.OnArrival(func(Entity, WorkerID) {
		called = true
		if dst.dirty || b.replicas[2] == nil || b.replicas[2].local.source == nil {
			t.Error("surroundings unavailable at arrival")
		}
	})
	done := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: -49}})
	a.publishDepartures()
	m := b.arrivals.claim()
	if m == nil {
		t.Fatal("missing offer")
	}
	// Inject an inherited sample on the claimant, independently of border selection.
	m.data.surroundings = []*sample{seed}
	m.resolve(b.land(m))
	a.settleEntities(false)
	if err := <-done; err != nil || !called {
		t.Fatal("failed landing", err)
	}
	if src.dirty || a.replicas[1] == nil || a.replicas[1].local.source == nil {
		t.Fatal("settlement projection still dirty without inbox updates")
	}
}
