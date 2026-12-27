package golem

import (
	"fmt"
	"math"
	"math/rand"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// Skipping an interior entity must never hide a crossing or a subscription.
func TestPartitionReachIsConservative(t *testing.T) {
	rng := rand.New(rand.NewSource(9))
	for layout := range 40 {
		c := PartitionConfig{Bounds: Bounds{Point{-300, -200}, Point{500, 400}}, WorkerFOI: float64(layout%4) * 20}
		for range 1 + rng.Intn(12) {
			c.Sites = append(c.Sites, Point{rng.Float64()*800 - 300, rng.Float64()*600 - 200})
		}
		part, err := newPartitioner(c)
		if err != nil {
			t.Fatal(err)
		}
		skipped := 0
		for range 4000 {
			q := Point{rng.Float64()*840 - 320, rng.Float64()*640 - 220}
			owner, ok := part.Locate(q)
			for id := range part.regions {
				r := part.reach(WorkerID(id))
				if r.Within(q.X, q.Y) {
					continue
				}
				skipped++
				if !ok || owner != WorkerID(id) {
					t.Fatalf("layout %d skips %v owned by %d in region %d", layout, q, owner, id)
				}
				for peer := range part.regions {
					if peer != id && part.sees(WorkerID(peer), q) {
						t.Fatalf("layout %d hides %v from %d", layout, q, peer)
					}
				}
			}
		}
		if len(c.Sites) == 1 && skipped == 0 {
			t.Fatal("a lone region has no interior")
		}
		for id := range part.regions {
			r := part.reach(WorkerID(id))
			if !r.Within(math.NaN(), 0) || !r.Within(0, math.Inf(1)) {
				t.Fatal("invalid position skipped")
			}
		}
	}
}

// A copy must end when its entity leaves through the interior, dies, or its ID
// begins another lifetime while the peer was not ticking.
func TestPartitionPublicationLifetime(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	e := person(1, -60)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	drive := func() { driveWorker(t, a); driveWorker(t, b) }
	drive()
	if _, ok := b.Replica(1); !ok || len(a.published) != 1 {
		t.Fatal("missing border copy")
	}
	e.SetPosition(-140, 0)
	drive()
	if _, ok := b.Replica(1); ok {
		t.Fatal("copy survived the move inside")
	}
	drive()
	if len(a.published) != 0 {
		t.Fatal("interior entity kept a publication")
	}
	e.SetPosition(-60, 0)
	drive()
	first, ok := b.Replica(1)
	if !ok {
		t.Fatal("copy did not return")
	}
	a.DeleteEntity(1)
	if err := a.CreateEntity(person(1, -61)); err != nil {
		t.Fatal(err)
	}
	drive()
	next, ok := b.Replica(1)
	if !ok || next.Generation <= first.Generation || next.Position.X != -61 {
		t.Fatal("reused ID kept the old lifetime", next)
	}
	a.DeleteEntity(1)
	driveWorker(t, b)
	if _, ok := b.Replica(1); ok || b.SessionsKnowing(1) != nil {
		t.Fatal("copy survived deletion")
	}
}

// An arrival gets baselines and exits without disturbing its new neighbours.
func TestPartitionArrivalKeepsArenaPath(t *testing.T) {
	srv, err := NewPartitionedServer(ServerConfig{CellSize: 8, Transport: TransportWebSocket, StateUpdateLane: StateUpdateLaneStream}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	workers := srv.Workers()
	a, b := workers[0], workers[2]
	join := func(w *Worker, sid, id int64, x float64) *sessionRoute {
		s := &Session{ID: sid}
		r := &sessionRoute{session: s}
		w.gateway.routes.Store(sid, r)
		w.routeSession(r)
		if err := w.SpawnAvatar(s, person(id, x), AvatarOptions{FOIRadius: 10}); err != nil {
			t.Fatal(err)
		}
		return r
	}
	join(a, 91, 1, -100)
	join(b, 92, 2, 100)
	for i := range int64(4) {
		if err := a.CreateEntity(person(10+i, -100-float64(i))); err != nil {
			t.Fatal(err)
		}
		if err := b.CreateEntity(person(20+i, 100+float64(i))); err != nil {
			t.Fatal(err)
		}
	}
	driveWorker(t, a)
	driveWorker(t, b)
	ch := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 101}})
	for len(b.transfers) > 0 {
		b.pending[<-b.transfers] = true
	}
	b.acceptPending()
	if err := <-ch; err != nil {
		t.Fatal(err)
	}
	b.interestMu.Lock()
	if !b.onlyArrivalsLocked() {
		t.Fatal("arrival needs the general path")
	}
	b.interest.UpdateGrid(b.reg)
	for sid, known := range b.restoreKnown {
		b.interest.RestoreKnown(sid, known)
	}
	b.interest.ComputeDiffsInto(&b.diffArena, nil)
	b.baselineArrivalsLocked()
	b.interestMu.Unlock()
	got := map[int64]string{}
	for _, s := range b.diffArena.Sessions {
		got[s.SessionID] = fmt.Sprint(s.EnterEnd-s.EnterStart, len(s.StayedDirect), s.ExitEnd-s.ExitStart)
	}
	// Five new neighbours and the avatar itself, against four that stayed behind.
	if got[91] != "6 0 4" || got[92] != "1 5 0" {
		t.Fatal("unexpected spans", got)
	}
	if len(b.restoreKnown)+len(b.foiOrphanKnown) != 0 || len(b.arrivedExits[91]) != 5 {
		t.Fatal("arrival not settled")
	}
	b.diffArena.Reset()
}

// Ingress must reach whichever Worker owns the route, exactly once.
func TestPartitionRouteNotification(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	var got string
	for _, w := range []*Worker{a, b} {
		w.OnMessage(func(_ *Session, data []byte) { got += fmt.Sprint(w.ID(), string(data), " ") })
		w.OnDisconnect(func(*Session) { got += fmt.Sprint(w.ID(), "end ") })
	}
	s := &Session{ID: 7}
	r := &sessionRoute{session: s}
	a.gateway.routes.Store(7, r)
	push := func(data string) {
		r.mu.Lock()
		r.queued = append(r.queued, pendingMsg{kind: msgMessage, sess: s, data: []byte(data)})
		r.notifyLocked()
		r.mu.Unlock()
	}
	push("x") // Before the connect event selects an owner.
	a.routeSession(r)
	a.drainRoutes()
	push("y")
	a.unroute(7)
	b.routeSession(r)
	b.unroute(7)
	a.routeSession(r)
	push("z")
	b.drainRoutes()
	a.drainRoutes()
	a.drainRoutes()
	push("w")
	r.mu.Lock()
	r.closed = true
	r.notifyLocked()
	r.mu.Unlock()
	a.unroute(7)
	b.routeSession(r)
	a.drainRoutes()
	b.drainRoutes()
	b.drainRoutes()
	if got != "0x 0y 0z 1w 1end " || b.gateway.route(7) != nil || len(b.ordered) != 0 {
		t.Fatal("lost, repeated or misrouted ingress", got)
	}
}

type privateWalker struct {
	*e2eEntity
	mask uint64
}

func (e *privateWalker) FullUpdate() ([]byte, error) {
	return []byte(fmt.Sprintf("full:%g:secret", e.x)), nil
}
func (e *privateWalker) PublicFullUpdate() ([]byte, error) {
	return []byte(fmt.Sprintf("full:%g", e.x)), nil
}
func (e *privateWalker) PublicReplicationMask(mask uint64) uint64 { return mask &^ 2 }
func (e *privateWalker) LastFlushMask() uint64                    { return e.mask }
func (e *privateWalker) MarshalDeltaMask(mask uint64) ([]byte, error) {
	if mask == 0 {
		return nil, nil
	}
	return []byte(fmt.Sprintf("delta%d:%g", mask, e.x)), nil
}

// Peers share the owner's frame unless a private field changed with it.
func TestPartitionReplicaPublicDelta(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	e := &privateWalker{e2eEntity: &e2eEntity{id: 1, x: -60, rev: 1}}
	if err := a.CreateEntity(e, 91); err != nil {
		t.Fatal(err)
	}
	drive := func(x float64, mask uint64) *replica {
		t.Helper()
		e.x, e.mask = x, mask
		e.bump()
		if err := a.publish(); err != nil {
			t.Fatal(err)
		}
		a.tick++
		if err := b.receiveReplicas(); err != nil {
			t.Fatal(err)
		}
		return b.replicas[1]
	}
	a.tick = 1
	flush := func(r *replica) (string, string) {
		data, err := r.FlushUpdate()
		if err != nil {
			t.Fatal(err)
		}
		return string(data), string(r.PublicFlushUpdate())
	}
	r := drive(-60, 1)
	r.dirty = false // The spawn frame covers the first sample.
	for _, tc := range []struct {
		x            float64
		mask         uint64
		data, public string
	}{
		{-59, 1, "delta1:-59", "delta1:-59"},
		{-58, 3, "delta3:-58", "delta1:-58"},
		{-57, 2, "delta2:-57", ""},
		{-56, 1, "delta1:-56", "delta1:-56"},
	} {
		if data, public := flush(drive(tc.x, tc.mask)); data != tc.data || public != tc.public {
			t.Fatalf("%v: got %q and %q", tc, data, public)
		}
	}
	drive(-55, 1)
	if data, public := flush(drive(-54, 1)); data != "full:-54:secret" || public != "full:-54" {
		t.Fatalf("a missed delta needs a baseline, got %q and %q", data, public)
	}
}
