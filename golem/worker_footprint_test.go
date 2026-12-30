package golem

import (
	"math/rand"
	"sync"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

type stationaryReporter struct{ slotTickEntity }

// Golem_DirectFlushSelf selects the optimized grid path for this fixture.
func (e *stationaryReporter) Golem_DirectFlushSelf() any { return e }

// Golem_AppendFlushUpdate emits no changes for a stationary entity.
func (e *stationaryReporter) Golem_AppendFlushUpdate(dst []byte, h *DirtyHandle) ([]byte, uint64, error) {
	if h != nil {
		h.ClearQueued()
	}
	return dst, 0, nil
}

// Golem_AppendDeltaMask emits no changes for a stationary entity.
func (e *stationaryReporter) Golem_AppendDeltaMask(dst []byte, _ uint64) ([]byte, error) {
	return dst, nil
}

func TestAuthorityGroupFootprint(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		workers := testWorkers(t)
		src, mid, far := workers[0], workers[1], workers[2]
		lead, avatar := person(1, -90), person(2, 88)
		if err := src.CreateEntity(lead); err != nil {
			t.Fatal(err)
		}
		if err := src.SpawnAvatar(&Session{ID: 91}, avatar, AvatarOptions{FOIRadius: 10, FOIMargin: 5}); err != nil {
			t.Fatal(err)
		}
		if err := src.SetAuthorityGroup(1, 2); err != nil {
			t.Fatal(err)
		}
		for _, w := range []*Worker{mid, far} {
			x := float64(4)
			if w == far {
				x = 96
			}
			id := int64(w.id + 2)
			var e Entity = person(id, x)
			if indexed {
				v := &stationaryReporter{}
				v.id, v.x, v.revision, v.full = id, x, 1, []byte("known")
				e = v
			}
			if err := w.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
		}
		driveWorker(t, far)
		if far.published[4] != nil || far.reg.AllDirectReporters() != indexed {
			t.Fatal("expected stationary interior entity", indexed)
		}
		pass := func() {
			driveWorker(t, src)
			driveWorker(t, far)
			driveWorker(t, mid)
			driveWorker(t, src)
		}
		check := func(id int64, visible bool) {
			t.Helper()
			_, known := src.interest.Known(91)[id]
			_, replicated := src.Replica(id)
			if known != visible || replicated != visible {
				t.Fatalf("indexed=%v id=%d known=%v replica=%v want=%v", indexed, id, known, replicated, visible)
			}
		}
		pass()
		check(3, false)
		check(4, true)
		if _, ok := far.Replica(2); !ok {
			t.Fatal("member invisible at its actual position")
		}
		if _, ok := far.Replica(1); ok {
			t.Fatal("lead leaked into member's local region")
		}
		first := src.footprint.published.Load()
		avatar.SetPosition(81, 0)
		pass()
		check(4, true) // exactly the FOI exit radius
		if !first.sees(Point{X: 103}, 15) {
			t.Fatal("subsequent tick mutated retained snapshot")
		}
		avatar.SetPosition(0, 0)
		pass()
		check(3, true)
		check(4, false)
		lead.SetPosition(-49, 0)
		driveWorker(t, src)
		acceptGroup(t, mid)
		if src.footprint.published.Load() != nil {
			t.Fatal("old owner retained coverage")
		}
		if mid.footprint.published.Load() != nil {
			t.Fatal("local members need no extra coverage")
		}
		result := mid.Teleport(1, TeleportTarget{Position: p.Vec3{X: 48}})
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if !mid.footprint.published.Load().sees(Point{X: 96}, 15) {
			t.Fatal("same-worker teleport did not update footprint")
		}
		mid.DeleteEntity(2)
		if mid.footprint.published.Load() != nil {
			t.Fatal("deleted member retained coverage")
		}
	}
}

func TestAuthorityGroupPassengerCoverage(t *testing.T) {
	root := audienceServer(t, StateUpdateLaneDatagram)
	src, dst, peer := root.Workers()[0], root.Workers()[1], root.Workers()[2]
	_, _, sid := partitionPeer(t, src)
	lead, passenger := person(1, -52), person(2, -53)
	if err := src.CreateEntity(lead); err != nil {
		t.Fatal(err)
	}
	if err := src.SpawnAvatar(root.gateway.route(sid).session, passenger, AvatarOptions{FOIRadius: 14, FOIMargin: 1}); err != nil {
		t.Fatal(err)
	}
	if err := src.CreateEntity(person(3, -66)); err != nil {
		t.Fatal(err)
	}
	if err := src.CreateEntity(person(4, 88)); err != nil {
		t.Fatal(err)
	}
	if err := peer.CreateEntity(person(5, 96)); err != nil {
		t.Fatal(err)
	}
	if err := src.SetAuthorityGroup(1, 2, 4); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, src)
	driveWorker(t, peer)
	driveWorker(t, dst)
	driveWorker(t, src)
	requireAudience(t, root, 3, sid)
	if _, ok := src.Replica(5); !ok {
		t.Fatal("outlying member has no surroundings on the source")
	}
	lead.SetPosition(-49, 0)
	passenger.SetPosition(-52, 0)
	driveWorker(t, src)
	acceptGroup(t, dst)
	// No other Worker has advanced since the group moved.
	driveWorker(t, dst)
	requireAudience(t, root, 3, sid)
	if _, ok := dst.Replica(5); !ok {
		t.Fatal("destination lost a third Worker's replica")
	}
	// The publisher must issue an exit even when it never observed the
	// temporary footprint on its new peer.
	dst.DeleteEntity(4)
	driveWorker(t, peer)
	driveWorker(t, dst)
	if _, ok := dst.Replica(5); ok {
		t.Fatal("borrowed replica outlived its subscription")
	}
	passenger.SetPosition(-48, 0)
	driveWorker(t, dst)
	driveWorker(t, src)
	driveWorker(t, dst)
	requireAudience(t, root, 3)
	if _, ok := dst.Replica(3); ok {
		t.Fatal("source did not end the inherited subscription")
	}
}

func TestRejectedAvatarKeepsCoverage(t *testing.T) {
	ws := testWorkers(t)
	src, dst := ws[0], ws[1]
	avatar := person(1, -60)
	if err := src.SpawnAvatar(&Session{ID: 91}, avatar, AvatarOptions{FOIRadius: 10, FOIMargin: 5}); err != nil {
		t.Fatal(err)
	}
	if err := dst.CreateEntity(person(2, 2)); err != nil {
		t.Fatal(err)
	}
	dst.AdmitTransfer(func(int64, Point) error { return p.ErrBusy })
	avatar.SetPosition(0, 0)
	for range 4 {
		driveWorker(t, src)
		driveWorker(t, dst)
	}
	if _, ok := src.interest.Known(91)[2]; !ok || src.Stats().Rejected == 0 {
		t.Fatal("avatar lost visibility after rejected crossing")
	}
	dst.AdmitTransfer(nil)
	driveWorker(t, src)
	driveWorker(t, dst)
	if src.footprint.published.Load() != nil || dst.AuthorityGeneration(1) == 0 {
		t.Fatal("successful retry did not retire temporary coverage")
	}
}

func TestAuthorityGroupFootprintIndex(t *testing.T) {
	w := testWorkers(t)[0]
	rng := rand.New(rand.NewSource(42))
	for id := int64(1); id <= 256; id++ {
		w.footprint.include(id, Point{rng.Float64()*500 - 250, rng.Float64()*500 - 250})
	}
	w.publishFootprint()
	f := w.footprint.published.Load()
	if f.cells == nil {
		t.Fatal("expected indexed footprint")
	}
	for range 5000 {
		q := Point{rng.Float64()*600 - 300, rng.Float64()*600 - 300}
		expected := false
		for _, position := range w.footprint.pending {
			d := position.sub(q)
			if d.dot(d) <= 225 {
				expected = true
				break
			}
		}
		if f.sees(q, 15) != expected {
			t.Fatalf("bad coverage at %v", q)
		}
	}
}

func TestAuthorityGroupFootprintConcurrentPublication(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	var wg sync.WaitGroup
	wg.Go(func() {
		for n := range 500 {
			a.footprint.include(1, Point{X: float64(n % 30)})
			a.publishFootprint()
		}
	})
	for range 500 {
		b.refreshFootprints()
		if b.footprint.peers != nil && !b.footprint.peers[0].sees(Point{X: 15}, 15) {
			t.Fatal("torn footprint")
		}
	}
	wg.Wait()
}
