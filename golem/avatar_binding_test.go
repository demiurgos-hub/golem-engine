package golem

import (
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func bindTestRoute(w *Worker, sid int64) *sessionRoute {
	r := &sessionRoute{session: &Session{ID: sid}}
	w.gateway.routes.Store(sid, r)
	w.routeSession(r)
	return r
}
func TestRetainedAvatarTakeover(t *testing.T) {
	ws := testWorkers(t)
	a, b := ws[0], ws[2]
	old := bindTestRoute(a, 11)
	next := bindTestRoute(a, 12)
	e := person(1, -100)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	opts := AvatarOptions{FOIRadius: 10}
	if err := a.BindAvatar(11, 1, opts); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	grant := a.gateway.authority(1).control.grant.Load()
	if a.BindAvatar(12, 1, opts) == nil || a.TakeOverAvatar(10, 12, 1, opts) == nil || a.TakeOverAvatar(11, 12, 1, AvatarOptions{FOIRadius: 10000}) == nil {
		t.Fatal("invalid binding accepted")
	}
	if err := a.TakeOverAvatar(11, 12, 1, opts); err != nil {
		t.Fatal(err)
	}
	if a.gateway.authority(1).control.grant.Load() == grant || a.interest.HasFOI(11) || !a.interest.HasFOI(12) || old.session.IsClosing() {
		t.Fatal("old grant or view survived")
	}
	old.closed = true
	old.notifyLocked()
	driveWorker(t, a)
	if owner, _ := a.Owner(1); owner != 12 || a.exitAvatarView[11] {
		t.Fatal(owner)
	}
	if err := a.UnbindAvatar(12); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Owner(1); ok {
		t.Fatal("unbound entity still owned")
	}
	if err := a.BindAvatar(12, 1, opts); err != nil {
		t.Fatal(err)
	}
	result := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
	a.publishDepartures()
	next.closed = true
	driveWorker(t, b)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if got, _ := b.Get(1); got != e || e.removed != 0 || b.gateway.route(12) != nil {
		t.Fatal("lost character or leaked session")
	}
	if _, ok := b.Owner(1); ok {
		t.Fatal("lingering character still owned")
	}
}
