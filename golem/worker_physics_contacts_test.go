package golem

import (
	"slices"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func contactFrame(t *testing.T, w *Worker, batch ...p.ContactEvent) []p.ContactEvent {
	t.Helper()
	var got []p.ContactEvent
	if err := w.OnPhysicsContact(func(events []p.ContactEvent) {
		got = append(got, events...)
		clear(events) // the receiver owns its batch
	}); err != nil {
		t.Fatal(err)
	}
	world := w.physics.world.(*workerAssemblyWorld)
	world.simulate = func(_ p.Frame, r *p.FrameResult) {
		r.Events = slices.Clone(batch)
	}
	w.tick++
	if err := w.physics.step(.05); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(world.pending.Events, batch) {
		t.Fatal("modified the accepted solver batch")
	}
	return got
}

func physicsOverlap(kind p.ContactKind, world uint64, a, b int64) p.ContactEvent {
	return p.ContactEvent{
		Pair: p.ContactPair{
			Kind: kind,
			A:    p.ColliderHandle{World: world, Index: 1, Generation: 1},
			B:    p.ColliderHandle{World: world, Index: 2, Generation: 1},
		},
		OwnerA: a, OwnerB: b, Phase: p.Enter, Force: p.Vec3{X: 3}, Normal: p.Vec3{Z: 1},
	}
}

func TestWorkerPhysicsContactsGroupTransfer(t *testing.T) {
	tx, _, dst := workerAssemblyFixture(t)
	a, b := tx.src, tx.dst
	if err := a.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	contactFrame(t, b)
	solid := physicsOverlap(p.SolidContact, 1, 1, 2)
	trigger := physicsOverlap(p.SensorContact, 1, 1, 2)
	if got := contactFrame(t, a, solid, trigger); !slices.Equal(got, []p.ContactEvent{solid, trigger}) {
		t.Fatal("initial overlap", got)
	}
	dst.landing = func(p.BodyHandle, float32, []p.BodyHandle) bool { return false }
	if err := contactHandoff(t, a, b, 1, 0); err == nil {
		t.Fatal("accepted blocked landing")
	}
	dst.landing = nil
	for _, move := range []struct {
		from, to *Worker
		x        float32
	}{{a, b, 0}, {b, a, -100}, {a, b, 0}} {
		if err := contactHandoff(t, move.from, move.to, 1, move.x); err != nil {
			t.Fatal(err)
		}
	}
	solid.Phase, solid.Reason = p.Exit, p.Teleported
	trigger.Phase, trigger.Reason = p.Exit, p.Teleported
	if got := contactFrame(t, a, solid, trigger); len(got) > 0 {
		t.Fatal("retired source cleanup ran gameplay", got)
	}
	// Reversed collider order and fresh handles. The first enter becomes
	// a stay, but subsequent swept exits and re-entries keep their fractions.
	solid = physicsOverlap(p.SolidContact, 2, 2, 1)
	trigger = physicsOverlap(p.SensorContact, 2, 2, 1)
	exit, enter := trigger, trigger
	exit.Phase, exit.Fraction, exit.Force = p.Exit, .2, p.Vec3{}
	enter.Fraction = .8
	got := contactFrame(t, b, solid, trigger, exit, enter)
	solid.Phase, trigger.Phase = p.Stay, p.Stay
	if !slices.Equal(got, []p.ContactEvent{solid, trigger, exit, enter}) {
		t.Fatalf("changed live contact order, force or phases: %+v", got)
	}
	if err := b.RemoveAuthorityGroup(1); err != nil {
		t.Fatal(err)
	}
	if err := contactHandoff(t, b, a, 1, -100); err != nil {
		t.Fatal(err)
	}
	for _, w := range []*Worker{b, a} {
		got = contactFrame(t, w)
		if len(got) != 2 || got[0].Pair.Kind == got[1].Pair.Kind {
			t.Fatalf("Worker %d: missing exit on empty frame: %+v", w.id, got)
		}
		for _, e := range got {
			if e.Phase != p.Exit || e.Reason != p.Teleported || e.Force != (p.Vec3{}) || e.Frame != w.tick || e.OwnerA != 2 || e.OwnerB != 1 {
				t.Fatalf("Worker %d: bad exit %+v", w.id, e)
			}
		}
		if got = contactFrame(t, w); len(got) > 0 || len(w.physics.contactHistory.receivers) != 0 {
			t.Fatal("exit repeated or retained history", got)
		}
	}
}

type restingContactWorld struct {
	*workerAssemblyWorld
	pairs [][2]p.BodyHandle
}

func (w *restingContactWorld) RestoreWorkerRestingContact(a p.BodyHandle, slotA int, b p.BodyHandle, slotB int) {
	w.pairs = append(w.pairs, [2]p.BodyHandle{a, b})
}

func TestWorkerPhysicsContactsRebuildOnlyLiveSolids(t *testing.T) {
	tx, src, _ := workerAssemblyFixture(t)
	w := tx.src
	world := &restingContactWorld{workerAssemblyWorld: src}
	w.physics.world = world
	if err := w.OnPhysicsContact(func([]p.ContactEvent) {}); err != nil {
		t.Fatal(err)
	}
	owners, valid := w.contactPair(1, 2)
	if !valid {
		t.Fatal("missing owners")
	}
	pending := w.physics.contactHistory.pending
	pending[physicsContactKey{owners: owners, kind: p.SolidContact}] = p.ContactEvent{}
	pending[physicsContactKey{owners: owners, kind: p.SensorContact}] = p.ContactEvent{}
	owners[1].lifetime++
	pending[physicsContactKey{owners: owners, kind: p.SolidContact}] = p.ContactEvent{}
	w.tick++
	if err := w.physics.step(.05); err != nil {
		t.Fatal(err)
	}
	want := [2]p.BodyHandle{w.physics.agents[1].body, w.physics.agents[2].body}
	if len(world.pairs) != 1 || world.pairs[0] != want {
		t.Fatal("wrong contacts nominated for recheck", world.pairs)
	}
}

func TestWorkerPhysicsContactsProxyCleanup(t *testing.T) {
	tx, _, _ := workerAssemblyFixture(t)
	a, b := tx.src, tx.dst
	old := physicsOverlap(p.SensorContact, 1, 1, 2)
	if got := contactFrame(t, b, old); len(got) != 0 {
		t.Fatal("gameplay from two non-authoritative owners", got)
	}
	if got := contactFrame(t, a, old); len(got) != 1 {
		t.Fatal("missing initial enter", got)
	}
	if err := contactHandoff(t, a, b, 1, -49); err != nil {
		t.Fatal(err)
	}
	for _, w := range []*Worker{a, b} {
		next := physicsOverlap(p.SensorContact, 2, 2, 1)
		old.Phase, old.Reason = p.Exit, p.Teleported
		got := contactFrame(t, w, old, next)
		if len(got) != 1 || got[0].Phase != p.Stay || got[0].Pair != next.Pair {
			t.Fatalf("Worker %d: lost continuity when splitting: %+v", w.id, got)
		}
	}
	if err := contactHandoff(t, b, a, 1, -59); err != nil {
		t.Fatal(err)
	}
	proxy := physicsOverlap(p.SensorContact, 2, 2, 1)
	proxy.Phase, proxy.Reason = p.Exit, p.Teleported
	merged := physicsOverlap(p.SensorContact, 3, 1, 2)
	if got := contactFrame(t, a, proxy, merged); len(got) != 1 || got[0].Phase != p.Stay {
		t.Fatal("rejoining the stationary authority replayed the proxy's cleanup or entry", got)
	}
	if got := contactFrame(t, b, proxy); len(got) != 0 {
		t.Fatal("departed receiver got an exit", got)
	}
}

func TestWorkerPhysicsContactsReusedOwner(t *testing.T) {
	tx, _, _ := workerAssemblyFixture(t)
	a := tx.src
	e := physicsOverlap(p.SolidContact, 1, 1, 2)
	contactFrame(t, a, e)
	a.DeleteEntity(2)
	if err := a.CreateEntity(&navigationTestEntity{id: 2}); err != nil {
		t.Fatal(err)
	}
	// A correction can retain the same local proxy collider despite reuse.
	e.Phase = p.Stay
	got := contactFrame(t, a, e)
	if len(got) != 2 || got[0].Phase != p.Exit || got[0].OwnerB != 0 || got[0].OwnerA != 1 ||
		got[1].Phase != p.Enter || got[1].OwnerB != 2 {
		t.Fatal("reused owner inherited a contact", got)
	}
}

type sweptContactWorld struct{ *workerAssemblyWorld }

func (*sweptContactWorld) WorkerContactAtStart(e p.ContactEvent, _ []p.BodyPath) bool {
	return e.Fraction == 0
}

func TestWorkerPhysicsContactsSweepReentry(t *testing.T) {
	tx, _, dst := workerAssemblyFixture(t)
	a, b := tx.src, tx.dst
	b.physics.world = &sweptContactWorld{dst}
	var got []p.ContactEvent
	if err := b.OnPhysicsContact(func(events []p.ContactEvent) { got = events }); err != nil {
		t.Fatal(err)
	}
	old := physicsOverlap(p.SensorContact, 1, 1, 2)
	contactFrame(t, a, old)
	if err := contactHandoff(t, a, b, 1, -49); err != nil {
		t.Fatal(err)
	}
	reentry := physicsOverlap(p.SensorContact, 2, 2, 1)
	reentry.Fraction = .65
	dst.simulate = func(_ p.Frame, r *p.FrameResult) {
		r.Events = []p.ContactEvent{reentry}
	}
	b.tick++
	if err := b.physics.step(.05); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Phase != p.Exit || got[0].Fraction != 0 || got[0].Force != (p.Vec3{}) || got[1] != reentry {
		t.Fatalf("teleport exit swallowed swept re-entry: %+v", got)
	}
}

func TestWorkerContactsRawDetector3D(t *testing.T) {
	for _, trigger := range []bool{false, true} {
		ws := testWorkers(t)
		a, b := ws[0], ws[1]
		observed := map[WorkerID]int{}
		for _, w := range ws {
			w.SetCollision3DBackend(collision3d.NewSimpleBackend())
			w.OnContact3D(func(cs []CollisionContact3D) {
				if len(cs) != 1 || (cs[0].Depth == 0) != trigger {
					t.Fatal("changed raw 3D detector batch", cs)
				}
				observed[w.id]++
			})
		}
		for id := int64(1); id <= 2; id++ {
			e := &navigationTestEntity{id: id}
			e.SetPosition3D(-51-float32(id)/2, 0, 0)
			if err := a.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			a.CollisionBackend3D().Add(id, CollisionSphere{R: 1}, 1, 1, trigger && id == 1)
		}
		if err := a.SetAuthorityGroup(1, 2); err != nil {
			t.Fatal(err)
		}
		a.stepCollision(.05)
		if err := contactHandoff(t, a, b, 1, -49); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			a.stepCollision(.05)
			b.stepCollision(.05)
		}
		if observed[a.id] != 1 || observed[b.id] != 2 || len(a.OverlapSphere(-49, 0, 0, 2, 1)) != 2 {
			t.Fatalf("raw reports or replica queries changed: %v", observed)
		}
	}
}

func TestWorkerPhysicsContactsReplacementInTransit(t *testing.T) {
	tx, _, _ := workerAssemblyFixture(t)
	a, b := tx.src, tx.dst
	old := physicsOverlap(p.SolidContact, 1, 1, 2)
	contactFrame(t, a, old)
	a.DeleteEntity(2)
	if err := b.CreateEntity(person(2, 0)); err != nil {
		t.Fatal(err)
	}
	b.Teleport(2, TeleportTarget{Position: p.Vec3{X: 100}})
	b.publishDepartures()
	if !a.gateway.authority(2).moving() {
		t.Fatal("replacement did not suspend")
	}
	old.Phase = p.Exit
	got := contactFrame(t, a, old)
	if len(got) != 1 || got[0].OwnerA != 1 || got[0].OwnerB != 0 {
		t.Fatal("stale contact addresses moving replacement", got)
	}
}
