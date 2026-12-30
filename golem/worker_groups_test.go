package golem

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func acceptGroup(t *testing.T, w *Worker) {
	t.Helper()
	for _, src := range w.gateway.workers {
		src.publishDepartures()
	}
	for len(w.transfers) > 0 {
		w.pending[<-w.transfers] = true
	}
	w.acceptPending()
	w.drainArrivals(1000000000)
	for _, src := range w.gateway.workers {
		src.settleEntities(false)
	}
}

func groupPeople(t *testing.T, w *Worker, ids ...int64) {
	t.Helper()
	for _, id := range ids {
		if err := w.CreateEntity(person(id, -96+float64(id))); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAuthorityGroupDeleteDuringHandoff(t *testing.T) {
	for _, phase := range []string{"departure", "arrival"} {
		t.Run(phase, func(t *testing.T) {
			ws := testWorkers(t)
			src, dst := ws[0], ws[1]
			groupPeople(t, src, 1, 2)
			if err := src.SetAuthorityGroup(1, 2); err != nil {
				t.Fatal(err)
			}
			passenger, _ := src.Get(2)
			src.OnDeparture(func(e Entity, _ WorkerID) {
				if phase == "departure" && e.EntityID() == 1 {
					src.DeleteEntity(2)
				}
			})
			var arrivals []int64
			dst.OnArrival(func(e Entity, _ WorkerID) {
				arrivals = append(arrivals, e.EntityID())
				if phase == "arrival" && e.EntityID() == 1 {
					dst.DeleteEntity(2)
					dst.DeleteEntity(2)
				}
				if got, ok := dst.Get(2); !ok || got != passenger || dst.AuthorityGeneration(2) == 0 {
					t.Fatal("arrival observed a partially deleted group")
				}
			})
			moveMessageEntity(t, src, dst, 1, 0)
			if !slices.Equal(arrivals, []int64{1, 2}) || passenger.(*walkingEntity).removed != 1 {
				t.Fatalf("arrivals %v, removals %d", arrivals, passenger.(*walkingEntity).removed)
			}
			if _, ok := dst.Get(2); ok || dst.AuthorityGeneration(2) != 0 || dst.AuthorityGeneration(1) == 0 {
				t.Fatal("deferred deletion did not retire only the passenger")
			}
		})
	}
}

type groupTeleportGuard struct{ allowed func(int64) bool }

func (g *groupTeleportGuard) SetTeleportGuard(allowed func(int64) bool) { g.allowed = allowed }

func TestAuthorityGroupResolutionFailure(t *testing.T) {
	w := testWorkers(t)[0]
	groupPeople(t, w, 1)
	var guard groupTeleportGuard
	w.guardPlanarTeleports(&guard)
	old := transfer2D
	t.Cleanup(func() { transfer2D = old })
	transfer2D = transferAdapter{component: func(*Worker, int64) (physicalComponent, error) {
		return physicalComponent{}, errors.New("unmanaged constraint")
	}}
	if guard.allowed(1) {
		t.Fatal("allowed a raw teleport despite unresolved joint topology")
	}
	w.offerCrossing(1, 2)
	if stats := w.Stats(); stats.Rejected != 1 || !strings.Contains(stats.LastRejection, "entity 1 to Worker 2: unmanaged constraint") {
		t.Fatal(stats)
	}
	transfer2D.component = func(*Worker, int64) (physicalComponent, error) {
		return physicalComponent{anchored: true}, nil
	}
	w.offerCrossing(1, 2)
	if w.Stats().Rejected != 1 {
		t.Fatal("stationary fixtures are not failed transfers")
	}
}

func TestAuthorityGroupTowing(t *testing.T) {
	workers := testWorkers(t)
	src, dst := workers[0], workers[1]
	groupPeople(t, src, 1, 2, 3, 4)
	for _, lead := range []int64{2, 4} {
		if err := src.SetAuthorityGroup(lead, lead-1); err != nil {
			t.Fatal(err)
		}
	}
	old := transfer2D
	t.Cleanup(func() { transfer2D = old })
	hitched := true
	transfer2D = transferAdapter{component: func(_ *Worker, id int64) (physicalComponent, error) {
		if hitched && (id == 2 || id == 4) {
			return physicalComponent{ids: []int64{4, 2}, jointed: true}, nil
		}
		return physicalComponent{}, nil
	}}
	for id := int64(1); id <= 4; id++ {
		if lead, ok := src.AuthorityGroup(id); !ok || lead != 2 {
			t.Fatalf("member %d has lead %d", id, lead)
		}
	}
	moveMessageEntity(t, src, dst, 2, 0)
	hitched = false
	for id, want := range map[int64]int64{1: 2, 2: 2, 3: 4, 4: 4} {
		if lead, ok := dst.AuthorityGroup(id); !ok || lead != want || src.groups[id] != nil {
			t.Fatalf("member %d after detachment has lead %d, want %d", id, lead, want)
		}
	}
}

func TestAuthorityGroupAssociations(t *testing.T) {
	for _, w := range []*Worker{NewServer(ServerConfig{}).Worker(), testWorkers(t)[0]} {
		groupPeople(t, w, 1, 2, 3, 4)
		if err := w.SetAuthorityGroup(2, 1, 3); err != nil {
			t.Fatal(err)
		}
		for _, err := range []error{
			w.SetAuthorityGroup(1, 4), w.SetAuthorityGroup(4, 3), w.SetAuthorityGroup(4, 4),
			w.SetAuthorityGroup(4, 99), w.SetAuthorityGroup(2, 3, 3), w.RemoveAuthorityGroup(3),
		} {
			if err == nil {
				t.Fatal("invalid group accepted")
			}
		}
		for _, id := range []int64{1, 2, 3} {
			if lead, ok := w.AuthorityGroup(id); !ok || lead != 2 {
				t.Fatalf("member %d lost lead", id)
			}
		}
		if err := w.SetAuthorityGroup(2, 1, 4); err != nil {
			t.Fatal(err)
		}
		if _, ok := w.AuthorityGroup(3); ok {
			t.Fatal("replacement retained removed member")
		}
		w.DeleteEntity(1)
		groupPeople(t, w, 1)
		if _, ok := w.AuthorityGroup(1); ok {
			t.Fatal("ID reuse revived explicit links")
		}
		if lead, ok := w.AuthorityGroup(4); !ok || lead != 2 {
			t.Fatal("member deletion dissolved group")
		}
		w.DeleteEntity(2)
		if _, ok := w.AuthorityGroup(4); ok {
			t.Fatal("lead deletion retained group")
		}
	}
}

func TestAuthorityGroupPhysicsGuard(t *testing.T) {
	s := NewServer(ServerConfig{})
	h := p.BodyHandle{World: 1, Index: 1, Generation: 1}
	state := p.BodyState{Handle: h, Owner: 1, Mode: p.FreeDynamic, Pose: p.Identity(), Anchor: p.Identity()}
	world := &physicsTestWorld{bodies: map[p.BodyHandle]p.BodyState{h: state}}
	if err := s.SetPhysicsWorld(world); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateEntity(&navigationTestEntity{id: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachPhysics(1, h, PhysicsAttachmentConfig{}); err != nil {
		t.Fatal(err)
	}
	groupPeople(t, s.Worker(), 2)
	if err := s.Worker().SetAuthorityGroup(2, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.TeleportPhysics(1, p.Identity()); !errors.Is(err, ErrAuthorityGroup) {
		t.Fatalf("group member moved through lower-level API: %v", err)
	}
}

func TestAuthorityGroupReplacementAndReversal(t *testing.T) {
	ordinary := NewServer(ServerConfig{}).Worker()
	groupPeople(t, ordinary, 1, 2)
	if err := ordinary.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	if err := ordinary.reg.ReplaceWithoutHooks([]registry.RestoreEntry{{Entity: person(1, 0)}, {Entity: person(2, 1)}}); err != nil {
		t.Fatal(err)
	}
	if err := ordinary.SetAuthorityGroup(2, 1); err != nil {
		t.Fatalf("restored IDs inherited old links: %v", err)
	}

	workers := testWorkers(t)
	a, b := workers[0], workers[2]
	groupPeople(t, a, 1, 2)
	if err := a.SetAuthorityGroup(2, 1); err != nil {
		t.Fatal(err)
	}
	var back <-chan error
	b.OnArrival(func(e Entity, _ WorkerID) {
		if e.EntityID() == 2 {
			back = b.Teleport(2, TeleportTarget{Position: p.Vec3{X: -94}})
		}
	})
	for range 10 {
		result := a.Teleport(2, TeleportTarget{Position: p.Vec3{X: 100}})
		acceptGroup(t, b)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		acceptGroup(t, a)
		if err := <-back; err != nil {
			t.Fatal(err)
		}
		if a.Len() != 2 || b.Len() != 0 || len(a.outgoing) != 0 || len(b.outgoing) != 0 {
			t.Fatal("incomplete reversal")
		}
	}
	driveWorker(t, b)
	driveWorker(t, a)
	if lead, ok := a.AuthorityGroup(1); !ok || lead != 2 {
		t.Fatal("reversal lost lead")
	}
}

func TestAuthorityGroupNavigationRollback(t *testing.T) {
	workers := testWorkers(t)
	src, dst := workers[0], workers[2]
	for _, w := range []*Worker{src, dst} {
		if err := w.SetSurfaceNavigation(&navigationTestBackend{revision: 1, project: func(pos surface.Vec3) bool { return pos.X < 102 }}, NavigationConfig{}); err != nil {
			t.Fatal(err)
		}
	}
	cfg := transferNavConfig
	cfg.StagedPhysics = false
	for id := int64(1); id <= 2; id++ {
		if err := src.CreateEntity(&navigationTestEntity{id: id, position: surface.Vec3{X: -100 + float64(id)*3}}); err != nil {
			t.Fatal(err)
		}
		if err := src.AttachNavigation(id, cfg); err != nil {
			t.Fatal(err)
		}
		if err := src.SetNavigationDestination(id, surface.Vec3{X: -60}); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	events := 0
	src.OnTransferSuspend(func(Entity, WorkerID) { events++ })
	src.OnTransferReturn(func(Entity, WorkerID, error) { events++ })
	result := src.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
	acceptGroup(t, dst)
	if err := <-result; err == nil || events != 4 {
		t.Fatal("failed to reject unsupported member")
	}
	for _, id := range []int64{1, 2} {
		if state, ok := src.NavigationAgentState(id); !ok || !state.HasDestination {
			t.Fatal("lost original intent")
		}
	}
	if err := <-src.Teleport(1, TeleportTarget{Position: p.Vec3{X: -85}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 2} {
		if state, ok := src.NavigationAgentState(id); !ok || state.HasDestination {
			t.Fatal("retained intent after teleport")
		}
	}
}

func TestAuthorityGroupSessionHandoff(t *testing.T) {
	workers := testWorkers(t)
	src, dst := workers[0], workers[2]
	old := make(map[int64]authority)
	for id := int64(1); id <= 2; id++ {
		session := &Session{ID: 40 + id}
		route := &sessionRoute{session: session}
		src.gateway.routes.Store(session.ID, route)
		src.routeSession(route)
		if err := src.SpawnAvatar(session, person(id, -100+float64(id)), AvatarOptions{FOIRadius: 10}); err != nil {
			t.Fatal(err)
		}
		src.JoinVisibilityGroup(session.ID, "party")
		src.SetEntityVisibilityGroup(id, "party")
		old[id] = src.gateway.authority(id)
	}
	if err := src.SetAuthorityGroup(2, 1); err != nil {
		t.Fatal(err)
	}
	if err := <-src.Teleport(1, TeleportTarget{}); !errors.Is(err, ErrAuthorityGroup) {
		t.Fatal(err)
	}
	var events []int64
	check := func(owner, peer *Worker) {
		t.Helper()
		for id := int64(1); id <= 2; id++ {
			if owner.AuthorityGeneration(id) == 0 || peer.AuthorityGeneration(id) != 0 {
				t.Fatal("partially published authority")
			}
			e, ok := owner.Get(id)
			if !ok || e.(*walkingEntity).srv != owner.Server || e.(*walkingEntity).spawned != 1 || e.(*walkingEntity).removed != 0 {
				t.Fatal("lost original game binding")
			}
			if lead, ok := owner.AuthorityGroup(id); !ok || lead != 2 {
				t.Fatal("lost group")
			}
			sid := id + 40
			if avatar, ok := owner.Avatar(sid); !ok || avatar != e || owner.gateway.route(sid).owner != owner {
				t.Fatal("partial avatar routing")
			}
			if _, ok := peer.Avatar(sid); ok {
				t.Fatal("old avatar index")
			}
			if foi, ok := owner.interest.SessionFOI(sid); !ok || foi.EntityID != id || foi.Radius != 10 {
				t.Fatal("lost FOI")
			}
			if !owner.visibility.Allows(sid, id) || owner.visibility.Allows(100, id) {
				t.Fatal("lost private visibility")
			}
			if oid, ok := owner.Owner(id); !ok || oid != sid {
				t.Fatal("lost command owner")
			}
		}
	}
	src.OnDeparture(func(e Entity, to WorkerID) { check(src, dst); events = append(events, -e.EntityID()) })
	dst.OnArrival(func(e Entity, from WorkerID) { check(dst, src); events = append(events, e.EntityID()) })
	result := src.Teleport(2, TeleportTarget{Position: p.Vec3{X: 100}})
	if int(dst.arrivals.reserved.Load()) != 1 || len(src.outgoing) != 2 {
		t.Fatal("not one reservation")
	}
	if !errors.Is(src.RemoveAuthorityGroup(2), ErrWorkerBusy) || !errors.Is(src.SetAuthorityGroup(2, 1), ErrWorkerBusy) {
		t.Fatal("changed pending group")
	}
	acceptGroup(t, dst)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(events, []int64{-1, -2, 1, 2}) {
		t.Fatal(events)
	}
	for id, a := range old {
		now := dst.gateway.authority(id)
		if !a.revoked.Load() || now.lifetime != a.lifetime || now.generation == a.generation {
			t.Fatal("bad authority fence")
		}
		e, _ := dst.Get(id)
		if e.(*walkingEntity).x != 98+float64(id) {
			t.Fatal("bad landing", e)
		}
	}
	if len(src.outgoing) != 0 || len(src.groups) != 0 {
		t.Fatal("stale reservation")
	}
}

func TestAuthorityGroupConcurrentCrossingsAndReuse(t *testing.T) {
	workers := testWorkers(t)
	src, left, right := workers[1], workers[0], workers[2]
	groupPeople(t, src, 1, 2, 3)
	if err := src.SetAuthorityGroup(2, 1, 3); err != nil {
		t.Fatal(err)
	}
	lead, _ := src.Get(2)
	lead.(*walkingEntity).SetPosition(75, 0)
	if err := src.publish(); err != nil {
		t.Fatal(err)
	}
	if int(right.arrivals.reserved.Load()) != 1 || int(left.arrivals.reserved.Load()) != 0 {
		t.Fatal("members offered to competing destinations")
	}
	acceptGroup(t, right)
	if right.Len() != 3 || src.Len() != 0 {
		t.Fatal("automatic crossing split group")
	}
	if err := right.RemoveAuthorityGroup(2); err != nil {
		t.Fatal(err)
	}
	if err := right.publish(); err != nil {
		t.Fatal(err)
	}
	if int(left.arrivals.reserved.Load()) != 2 {
		t.Fatal("detached members stayed bound")
	}
	acceptGroup(t, left)
	acceptGroup(t, left)
	if err := left.SetAuthorityGroup(1, 3); err != nil {
		t.Fatal(err)
	}
	result := left.Teleport(1, TeleportTarget{Position: p.Vec3{X: 80}})
	left.DeleteEntity(3)
	groupPeople(t, left, 3)
	if !errors.Is(<-result, ErrAuthority) {
		t.Fatal("deletion did not cancel transfer")
	}
	acceptGroup(t, right)
	if left.Len() != 2 || right.Len() != 1 || len(left.outgoing) != 0 {
		t.Fatal("reuse moved a replacement")
	}
}

type groupActor struct {
	*navigationTestEntity
	rotation p.Quat
}

// AuthorityRotation returns the gameplay orientation.
func (a *groupActor) AuthorityRotation() p.Quat { return a.rotation }

// SetAuthorityRotation records the accepted orientation.
func (a *groupActor) SetAuthorityRotation(q p.Quat) { a.rotation = q }

func TestAuthorityGroupRigidLanding(t *testing.T) {
	workers := testWorkers(t)
	src, dst := workers[0], workers[2]
	a, b := collision3d.NewSimpleBackend(), collision3d.NewSimpleBackend()
	src.SetCollision3DBackend(a)
	dst.SetCollision3DBackend(b)
	var actors []*groupActor
	for id := int64(1); id <= 3; id++ {
		v := &groupActor{navigationTestEntity: &navigationTestEntity{id: id}, rotation: p.Identity().Rotation}
		v.SetPosition3D(-100+float32(id-1)*2, 2, 1)
		if err := src.CreateEntity(v); err != nil {
			t.Fatal(err)
		}
		a.Add(id, collision3d.Sphere{R: .5}, 1, 1, false)
		a.Update(id, v.position.X, 2, 1)
		actors = append(actors, v)
	}
	if err := src.SetAuthorityGroup(1, 2, 3); err != nil {
		t.Fatal(err)
	}
	initial := src.AuthorityGeneration(1)
	target := TeleportTarget{Position: p.Vec3{X: -96, Y: 2, Z: 1}, Rotation: p.Quat{Y: 1}}
	if err := <-src.Teleport(1, target); err != nil {
		t.Fatal(err)
	}
	for i, v := range actors {
		if v.position.X != -96-float64(2*i) || v.rotation != target.Rotation || src.AuthorityGeneration(1) != initial {
			t.Fatal("non-rigid local teleport", v)
		}
	}
	b.Add(99, collision3d.Sphere{R: .5}, 1, 1, false)
	b.Update(99, 104.75, 2, 1)
	target = TeleportTarget{Position: p.Vec3{X: 100, Y: 2, Z: 1}, Rotation: p.Identity().Rotation}
	calls := 0
	src.OnDeparture(func(Entity, WorkerID) { calls++ })
	jump := func() error {
		result := src.Teleport(1, target)
		acceptGroup(t, dst)
		return <-result
	}
	if err := jump(); err == nil || calls != 0 || src.Len() != 3 || dst.Len() != 0 {
		t.Fatal("last member obstruction did not reject whole group", err)
	}
	for i, v := range actors {
		if v.position.X != -96-float64(2*i) || v.rotation.Y != 1 {
			t.Fatal("rejection moved an entity")
		}
	}
	target.Placement.MaxPenetration = .25
	if err := jump(); err != nil {
		t.Fatal(err)
	}
	for i, v := range actors {
		if v.position.X != 100+float64(2*i) || v.rotation != target.Rotation || calls != 3 {
			t.Fatal("bad distant group teleport")
		}
		if _, _, _, _, ok := a.ShapeFor(v.id); ok {
			t.Fatal("stale collider")
		}
		if _, _, _, _, ok := b.ShapeFor(v.id); !ok {
			t.Fatal("collider missing")
		}
	}
}

func TestAuthorityGroupTopologyAndRollback(t *testing.T) {
	prior2, prior3, priorContacts := transfer2D, transfer3D, prepareContactTransfer
	t.Cleanup(func() { transfer2D, transfer3D, prepareContactTransfer = prior2, prior3, priorContacts })
	workers := testWorkers(t)
	src, dst := workers[0], workers[2]
	groupPeople(t, src, 1, 2, 3, 4, 5)
	connected, fixed := true, false
	transfer2D = transferAdapter{component: func(w *Worker, id int64) (physicalComponent, error) {
		if connected && (id == 1 || id == 2) {
			return physicalComponent{ids: []int64{1, 2}, jointed: true}, nil
		}
		return physicalComponent{}, nil
	}}
	transfer3D = transferAdapter{component: func(w *Worker, id int64) (physicalComponent, error) {
		if id == 2 || id == 3 {
			return physicalComponent{ids: []int64{2, 3}, jointed: true, anchored: fixed}, nil
		}
		return physicalComponent{}, nil
	}}
	if lead, ok := src.AuthorityGroup(3); !ok || lead != 1 {
		t.Fatal("automatic lead", lead, ok)
	}
	if err := src.SetAuthorityGroup(3, 4); err != nil {
		t.Fatal(err)
	}
	if err := src.SetAuthorityGroup(1, 5); !errors.Is(err, ErrAuthorityGroup) {
		t.Fatal("conflicting physical lead", err)
	}
	if lead, _ := src.AuthorityGroup(1); lead != 3 {
		t.Fatal("explicit lead not propagated")
	}
	target := TeleportTarget{Position: p.Vec3{X: 100}}
	fixed = true
	if err := <-src.Teleport(3, target); !errors.Is(err, ErrAuthorityGroup) {
		t.Fatal("anchor moved", err)
	}
	fixed = false
	pending := src.Teleport(3, target)
	connected = false
	acceptGroup(t, dst)
	if !errors.Is(<-pending, ErrAuthority) || len(src.outgoing) != 0 {
		t.Fatal("stale topology")
	}
	connected = true
	var events string
	src.OnDeparture(func(Entity, WorkerID) { events += "D" })
	transfer2D.prepare = func(tx *workerTransfer) (transferStage, error) {
		if len(tx.members) != 4 || !tx.exclude[1] || !tx.exclude[4] || tx.transform.Position.X != 193 {
			t.Fatal("invalid stage inputs", tx)
		}
		events += "a"
		return transferStage{rollback: func() error { events += "A"; return nil }, commit: func() { events += "X" }}, nil
	}
	transfer3D.prepare = func(*workerTransfer) (transferStage, error) {
		events += "b"
		return transferStage{rollback: func() error { events += "B"; return nil }}, nil
	}
	prepareContactTransfer = func(*workerTransfer) (transferStage, error) {
		return transferStage{validate: func() error { return p.ErrBusy }}, nil
	}
	pending = src.Teleport(3, target)
	acceptGroup(t, dst)
	if !errors.Is(<-pending, p.ErrBusy) || events != "abBA" || len(src.outgoing) != 0 || src.Len() != 5 || dst.Len() != 0 {
		t.Fatal("failed rollback", events)
	}
	src.DeleteEntity(4)
	if lead, ok := src.AuthorityGroup(1); !ok || lead != 3 {
		t.Fatal("losing a passenger changed the jointed assembly's lead")
	}
	if err := src.RemoveAuthorityGroup(3); err != nil {
		t.Fatal(err)
	}
	if lead, _ := src.AuthorityGroup(3); lead != 1 {
		t.Fatal("automatic lead not restored")
	}
}
