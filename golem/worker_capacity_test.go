package golem

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestSuspensionRotation(t *testing.T) {
	ws := scheduledWorkers(t, 3)
	a, b, c := ws[0], ws[1], ws[2]
	q := &c.arrivals
	q.detached.Store(maxDetached)
	first := a.newMigration(c, loginMove)
	other := b.newMigration(c, teleportMove)
	crossing := a.newMigration(c, crossingMove)
	later := a.newMigration(c, loginMove)
	if q.takeSlot(first) || q.takeSlot(other) || q.takeSlot(crossing) || q.takeSlot(later) || len(q.waiting) != 3 {
		t.Fatal("missing waiters")
	}
	q.detached.Add(-1)
	if q.takeSlot(later) || q.takeSlot(other) || !q.takeSlot(first) || q.takeSlot(later) {
		t.Fatal("lane overtook first waiter")
	}
	q.detached.Add(-1)
	if q.takeSlot(later) || !q.takeSlot(other) {
		t.Fatal("repeated login bypassed teleport")
	}
	q.withdraw(crossing)
	q.detached.Add(-2)
	if !q.takeSlot(other) || !q.takeSlot(later) || len(q.waiting) != 0 {
		t.Fatal("unused capacity")
	}
}

func TestMigrationBoundedContention(t *testing.T) {
	ws := scheduledWorkers(t, 3)
	a, b, c := ws[0], ws[1], ws[2]
	var moves, logins int
	for i := range maxDetached + 3 {
		sid := int64(100 + i)
		bindTestRoute(a, sid)
		if err := a.MoveSession(sid, c.id, func(_ *Worker, s *Session, err error) {
			if err != nil || s.ID != int64(logins+100) {
				t.Fatal(err, s.ID, logins)
			}
			logins++
		}); err != nil {
			t.Fatal(err)
		}
	}
	a.publishSessions()
	for i, src := range []*Worker{a, b} {
		id := int64(1 + i)
		if err := src.CreateEntity(person(id, float64(i*100))); err != nil {
			t.Fatal(err)
		}
		if err := src.TeleportOnTick(id, TeleportTarget{Position: p.Vec3{X: 200}}, func(_ *Worker, _ Entity, err error) {
			if err != nil {
				t.Fatal(err)
			}
			moves++
		}); err != nil {
			t.Fatal(err)
		}
		src.publishDepartures()
	}
	if err := b.CreateEntity(person(3, 200)); err != nil {
		t.Fatal(err)
	}
	b.offerCrossing(3, c.id)
	b.publishDepartures()
	if len(c.arrivals.waiting) != 4 {
		t.Fatal("missing contention", len(c.arrivals.waiting))
	}
	for range 4 {
		c.drainArrivals(0)
		a.publishSessions()
		a.publishDepartures()
		b.publishDepartures()
	}
	if len(c.arrivals.waiting) != 1 || c.arrivals.waiting[0].lane.kind != loginMove {
		t.Fatal("starved entity lane")
	}
	for range 3 {
		c.drainArrivals(time.Second)
		a.settleSessions(false)
		a.publishSessions()
		a.settleEntities(false)
		b.settleEntities(false)
	}
	if moves != 2 || logins != maxDetached+3 || c.Len() != 3 || c.Stats().Pending != 0 || len(c.arrivals.waiting) != 0 {
		t.Fatal(moves, logins, c.Stats())
	}
}

func TestSameSiteSessionBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := scheduledWorkers(t, 1)[0]
		n := 0
		for i := range maxDetached + 1 {
			sid := int64(i + 1)
			r := bindTestRoute(w, sid)
			epoch := r.epoch
			if err := w.MoveSession(sid, w.id, func(dst *Worker, s *Session, err error) {
				n++
				if dst != w || err != nil || s.ID != int64(n) || r.epoch != epoch || r.broadcast != nil {
					t.Fatal("out of order or detached", n, s.ID, err)
				}
				time.Sleep(1200 * time.Microsecond)
			}); err != nil {
				t.Fatal(err)
			}
		}
		w.publishSessions()
		for n < maxDetached+1 {
			prev := n
			if err := w.step(.02, 20*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			if n != min(prev+5, maxDetached+1) {
				t.Fatal("ignored budget", n, prev)
			}
		}
		w.settleSessions(false)
		if w.Stats().Pending != 0 || w.Stats().SessionMoves != maxDetached+1 || w.TakeHandoffStats().SessionMoves != maxDetached+1 || w.gateway.moving.Load() != 0 {
			t.Fatal(w.Stats())
		}
	})
}

func TestFollowSessionKeepsView(t *testing.T) {
	for _, mode := range []string{"remote", "local", "replace", "close", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			ws := testWorkers(t)
			a, b, c := ws[0], ws[1], ws[2]
			r := bindTestRoute(a, 7)
			old := person(10, -100)
			old.bump()
			if err := a.CreateEntity(old); err != nil {
				t.Fatal(err)
			}
			if err := a.AssignFOI(7, 10, 8, 0); err != nil {
				t.Fatal(err)
			}
			driveWorker(t, a)
			if err := b.CreateEntity(person(1, 0)); err != nil {
				t.Fatal(err)
			}
			expected := c
			var want error
			if mode == "local" {
				expected = a
			}
			calls := 0
			if err := a.MoveSessionToEntity(7, 1, func(w *Worker, _ *Session, err error) {
				calls++
				if w != expected || !errors.Is(err, want) || w.foiOrphanKnown[7][10] != old.StateRevision() {
					t.Error("wrong route or floor", w.id, err, w.foiOrphanKnown[7])
				}
				if _, ok := w.restoreKnown[7][10]; !ok {
					t.Error("lost known entity")
				}
			}); err != nil {
				t.Fatal(err)
			}
			a.publishSessions()
			m := a.relocations[0]
			view := m.login.view
			epoch := r.epoch
			r.queued = append(r.queued, pendingMsg{kind: msgMessage, sess: r.session, data: []byte("original")})
			r.refreshAck = true
			x := float32(100)
			if mode == "local" {
				x = -100
			}
			result := b.Teleport(1, TeleportTarget{Position: p.Vec3{X: x}})
			b.publishDepartures()
			a.settleSessions(false)
			if b.arrivals.logins.Load() != 0 || m.destination != nil || m.recalled || m.failure != nil || !m.suspended.IsZero() || r.owner != nil || r.broadcast == nil || a.localSessions[7] != nil {
				t.Fatal("stale login attempt")
			}
			driveWorker(t, a)
			if mode != "local" {
				driveWorker(t, c)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			b.settleEntities(false)
			if epoch != r.epoch || m.login.view != view || len(r.queued) != 1 || !r.refreshAck {
				t.Fatal("discarded detached state")
			}
			switch mode {
			case "shutdown":
				a.settleSessions(true)
			case "close":
				r.closed = true
				expected, want = a, ErrWorkerUnavailable
				a.settleSessions(false)
			case "replace":
				c.DeleteEntity(1)
				if err := c.CreateEntity(person(1, 100)); err != nil {
					t.Fatal(err)
				}
				expected, want = a, ErrAuthority
				a.settleSessions(false)
			default:
				a.publishSessions()
				expected.drainArrivals(time.Second)
				a.settleSessions(false)
			}
			if (mode == "shutdown" && calls != 0) || (mode != "shutdown" && calls != 1) || a.gateway.moving.Load() != 0 || r.broadcast != nil || r.epoch != epoch+1 || len(r.queued) != 1 || !r.refreshAck {
				t.Fatal("did not terminate once", calls, r.epoch, epoch)
			}
		})
	}
}

func TestSuspensionWaiterCleanup(t *testing.T) {
	for _, mode := range []string{"delete", "snapshot", "shutdown"} {
		ws := scheduledWorkers(t, 2)
		a, b := ws[0], ws[1]
		b.arrivals.detached.Store(maxDetached)
		if err := a.CreateEntity(person(1, 0)); err != nil {
			t.Fatal(err)
		}
		a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
		a.publishDepartures()
		if len(b.arrivals.waiting) != 1 || a.incident != 0 || b.incident != 0 {
			t.Fatal("missing waiter")
		}
		switch mode {
		case "delete":
			a.DeleteEntity(1)
		case "shutdown":
			a.settleEntities(true)
		case "snapshot":
			c := a.gateway.root.newCapture(1)
			c.progress[0].Store(snapshotClosing)
			a.gateway.snapshots.active.Store(c)
			a.publishDepartures()
		}
		if len(b.arrivals.waiting) != 0 {
			t.Fatal("stale waiter", mode)
		}
	}
}
