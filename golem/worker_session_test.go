package golem

import (
	"errors"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestSessionMoveTails(t *testing.T) {
	ws := testWorkers(t)
	a, b := ws[0], ws[1]
	r := bindTestRoute(a, 7)
	if err := b.CreateEntity(person(1, 0)); err != nil {
		t.Fatal(err)
	}
	var events string
	a.SetPlayerCommandRouter(func(sid int64, _ Entity, v any) error {
		events += v.(string)
		return a.MoveSession(sid, 1, func(w *Worker, s *Session, err error) {
			if err != nil || w != b {
				t.Fatal("failed relocation", err)
			}
			events += "B"
			if err := w.BindAvatar(s.ID, 1, AvatarOptions{}); err != nil {
				t.Fatal(err)
			}
		})
	}, nil)
	b.SetPlayerCommandRouter(func(sid int64, e Entity, v any) error {
		if sid != 7 || e == nil {
			t.Fatal("unauthorized")
		}
		events += v.(string)
		return nil
	}, nil)
	a.OnMessage(func(s *Session, _ []byte) {
		if err := a.RoutePlayerCommand(s.ID, 0, "a", PlayerCommandStream); err != nil {
			t.Fatal(err)
		}
		if err := a.RoutePlayerCommand(s.ID, 1, "b", PlayerCommandStream); err != nil {
			t.Fatal(err)
		}
	})
	b.OnMessage(func(_ *Session, data []byte) { events += string(data) })
	for _, v := range []string{"first", "c", "d"} {
		r.queued = append(r.queued, pendingMsg{kind: msgMessage, sess: r.session, data: []byte(v)})
	}
	r.notifyLocked()
	driveWorker(t, a)
	r.queued = append(r.queued, pendingMsg{kind: msgMessage, sess: r.session, data: []byte("e")})
	r.notifyLocked()
	a.gate.Lock()
	driveWorker(t, b)
	a.gate.Unlock()
	driveWorker(t, a)
	if events != "a" {
		t.Fatal(events)
	}
	driveWorker(t, b)
	driveWorker(t, a)
	driveWorker(t, b)
	if events != "aBbcde" || r.owner != b || b.MoveSession(7, 0, func(*Worker, *Session, error) {}) == nil {
		t.Fatal(events)
	}
}

func TestSessionMoveLifetime(t *testing.T) {
	ws := testWorkers(t)
	a, b, c := ws[0], ws[1], ws[2]
	r := bindTestRoute(a, 7)
	if err := b.CreateEntity(person(1, 0)); err != nil {
		t.Fatal(err)
	}
	calls := 0
	if err := a.MoveSessionToEntity(7, 1, func(w *Worker, s *Session, err error) {
		calls++
		if !errors.Is(err, ErrAuthority) || w != a {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	b.DeleteEntity(1)
	if err := b.CreateEntity(person(1, 0)); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, b)
	driveWorker(t, a)
	if calls != 1 || r.owner != a {
		t.Fatal(calls)
	}
	if err := a.MoveSessionToEntity(7, 1, func(w *Worker, s *Session, err error) {
		calls++
		if err != nil || w != c {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	done := b.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
	driveWorker(t, c)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if calls != 2 || r.owner != c {
		t.Fatal(calls)
	}
	if err := c.MoveSession(7, 0, func(w *Worker, s *Session, err error) {
		calls++
		if err == nil || w != c {
			t.Fatal("unexpected success")
		}
	}); err != nil {
		t.Fatal(err)
	}
	r.closed = true
	r.notifyLocked()
	driveWorker(t, c)
	driveWorker(t, a)
	if calls != 3 || a.gateway.route(7) != nil || a.gateway.moves.active.Load() {
		t.Fatal("disconnect leaked")
	}
}

func TestSessionMoveSameWorker(t *testing.T) {
	w := testWorkers(t)[0]
	r := bindTestRoute(w, 5)
	calls := 0
	if err := w.MoveSession(5, w.ID(), func(dst *Worker, s *Session, err error) {
		calls++
		if dst != w || err != nil || s != r.session {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if calls != 0 || w.MoveSession(5, 1, func(*Worker, *Session, error) {}) != ErrWorkerBusy {
		t.Fatal("duplicate move admitted")
	}
	driveWorker(t, w)
	if calls != 1 {
		t.Fatal(calls)
	}
}
