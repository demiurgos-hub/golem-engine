package golem

import "testing"

func TestMoveSessionRemovedView(t *testing.T) {
	for _, mode := range []string{"live", "pending", "flushed", "withdrawn", "reassigned"} {
		t.Run(mode, func(t *testing.T) {
			ws := testWorkers(t)
			a, b, c := ws[1], ws[0], ws[2]
			const sid = 10
			bindTestRoute(a, sid)
			old := person(1, 0)
			old.bump()
			old.bump()
			if mode == "withdrawn" {
				old.x = -51
				if err := b.CreateEntity(old); err != nil {
					t.Fatal(err)
				}
				driveWorker(t, b)
			} else if err := a.CreateEntity(old); err != nil {
				t.Fatal(err)
			}
			if err := a.AssignFOI(sid, 1, 8, 0); err != nil {
				t.Fatal(err)
			}
			driveWorker(t, a)
			a.RemoveFOI(sid)
			if _, ok := a.foiOrphanKnown[sid][1]; !ok {
				t.Fatal("old entity not in view")
			}
			want := old.StateRevision()
			switch mode {
			case "pending", "flushed":
				a.DeleteEntity(1)
				want++
				if mode == "flushed" {
					driveWorker(t, a)
				}
				if err := a.CreateEntity(person(1, 0)); err != nil {
					t.Fatal(err)
				}
			case "withdrawn":
				if err := a.dropReplica(1, true); err != nil {
					t.Fatal(err)
				}
			case "reassigned":
				if err := a.AssignFOI(sid, 1, 8, 0); err != nil {
					t.Fatal(err)
				}
			}
			for _, pair := range [][2]*Worker{{a, b}, {b, c}} {
				src, dst := pair[0], pair[1]
				if err := src.MoveSession(sid, dst.ID(), func(w *Worker, _ *Session, err error) {
					if err != nil || w != dst {
						t.Fatal(err)
					}
				}); err != nil {
					t.Fatal(err)
				}
				src.publishSessions()
				dst.drainArrivals(50000000)
				if got := dst.foiOrphanKnown[sid][1]; got != want {
					t.Fatalf("Worker %d got revision %d want %d", dst.ID(), got, want)
				}
			}
			if err := c.CreateEntity(person(2, 100)); err != nil {
				t.Fatal(err)
			}
			if err := c.CreateEntity(person(3, 101)); err != nil {
				t.Fatal(err)
			}
			c.SetEntityVisibilityGroup(3, "hidden")
			if err := c.AssignFOI(sid, 2, 8, 0); err != nil {
				t.Fatal(err)
			}
			driveWorker(t, c)
			if len(c.foiOrphanKnown) != 0 || len(c.interest.Known(sid)) != 1 {
				t.Fatal("unreconciled or unauthorized view", c.interest.Known(sid))
			}
		})
	}
}

func TestMovedAvatarExitConsumed(t *testing.T) {
	ws := testWorkers(t)
	a, b := ws[0], ws[2]
	bindTestRoute(a, 11)
	if err := a.CreateEntity(person(1, -100)); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateEntity(person(2, 100)); err != nil {
		t.Fatal(err)
	}
	if err := a.BindAvatar(11, 1, AvatarOptions{FOIRadius: 8}); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	if err := a.UnbindAvatar(11); err != nil {
		t.Fatal(err)
	}
	if err := a.AssignFOI(11, 2, 8, 0); err != nil {
		t.Fatal(err)
	}
	if err := a.MoveSession(11, b.ID(), func(*Worker, *Session, error) {}); err != nil {
		t.Fatal(err)
	}
	a.publishSessions()
	driveWorker(t, b)
	if b.exitAvatarView[11] {
		t.Error("retained forced exit after arrival")
	}
	b.RemoveFOI(11)
	driveWorker(t, b)
	if _, ok := b.foiOrphanKnown[11][2]; !ok {
		t.Error("ordinary removal did not freeze the next view")
	}
}
