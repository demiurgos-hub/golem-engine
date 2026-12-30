package golem

import (
	"errors"
	"slices"
	"testing"
)

// TestPlayerCommandsLocalPublication checks grants across rollback and ID reuse.
func TestPlayerCommandsLocalPublication(t *testing.T) {
	w := testWorkers(t)[0]
	playerCommandSession(t, w, 17)
	var got []Entity
	w.SetPlayerCommandRouter(func(_ int64, target Entity, _ any) error {
		got = append(got, target)
		return nil
	}, nil)
	send := func() {
		t.Helper()
		if err := w.RoutePlayerCommand(17, 1, "move", PlayerCommandStream); err != nil {
			t.Fatal(err)
		}
	}
	first := person(1, -100)
	if err := w.CreateEntity(first, 17); err != nil {
		t.Fatal(err)
	}
	send()
	w.SetOwner(1, 18)
	send()
	w.SetOwner(1, 17)
	send()
	w.DeleteEntity(1)
	send()

	rollback := errors.New("cancel setup")
	if err := w.CreateEntityWithSetup(person(1, -100), func(e Entity) (func() error, error) {
		if target, ok := w.OwnedEntity(1, 17); !ok || target != e {
			t.Fatal("expected a provisional owner")
		}
		send()
		return nil, rollback
	}, 17); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	next := &replacingActor{walkingEntity: person(1, -100), spawn: send}
	if err := w.CreateEntity(next, 17); err != nil {
		t.Fatal(err)
	}
	send()
	if !slices.Equal(got, []Entity{first, first, next, next}) {
		t.Fatalf("unexpected local deliveries: %v", got)
	}
}

type playerTransferProbe struct {
	*walkingEntity
	duringMove func()
}

// SetPosition probes the handoff between registry installation and authority publication.
func (p *playerTransferProbe) SetPosition(x, y float32) {
	p.walkingEntity.SetPosition(x, y)
	p.duringMove()
}

// TestPlayerCommandsLocalAuthorityAcrossHandoffs moves the session and its pet separately.
func TestPlayerCommandsLocalAuthorityAcrossHandoffs(t *testing.T) {
	ws := testWorkers(t)
	a, b, c := ws[0], ws[1], ws[2]
	r := playerCommandSession(t, a, 17)
	avatar := &playerTransferProbe{walkingEntity: person(1, -100)}
	pet := person(2, -100)
	if err := a.SpawnAvatar(r.session, avatar, AvatarOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateEntity(pet, 17); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range ws {
		w.SetPlayerCommandRouter(func(_ int64, target Entity, v any) error {
			if e, _ := w.Get(target.EntityID()); e != target || w.AuthorityGeneration(target.EntityID()) == 0 {
				t.Fatal("dispatched before authority publication or after withdrawal")
			}
			got = append(got, v.(string))
			return nil
		}, func(_ *Session, _ PlayerCommandLane, err error) { t.Fatal(err) })
	}
	send := func(w *Worker, id int64, name string) {
		t.Helper()
		if err := w.RoutePlayerCommand(17, id, name, PlayerCommandUnordered); err != nil {
			t.Fatal(err)
		}
	}
	a.OnTransferSuspend(func(e Entity, _ WorkerID) {
		if e == avatar {
			send(a, 1, "departure")
			send(a, 2, "pet")
		}
	})
	avatar.duringMove = func() {
		if _, ok := b.reg.OwnedEntity(1, 17); !ok || b.AuthorityGeneration(1) != 0 {
			t.Fatal("expected registry installation before publication")
		}
		if _, visible := b.Get(1); visible {
			t.Fatal("staged entity visible through Get")
		}
		if _, owned := b.OwnedEntity(1, 17); owned {
			t.Fatal("staged entity authorized before publication")
		}
		send(b, 1, "in transit")
	}
	b.OnArrival(func(e Entity, _ WorkerID) {
		if e == avatar {
			send(b, 2, "left behind")
			send(b, 1, "arrival")
		}
	})
	send(a, 1, "start")
	moveMessageEntity(t, a, b, 1, 0)
	a.drainRequests()
	b.drainRequests()
	b.drainRoutes()
	moveMessageEntity(t, a, b, 2, 0)
	send(b, 2, "together")
	moveMessageEntity(t, b, c, 2, 100)
	send(b, 2, "pet moved")
	c.drainRequests()
	b.drainRoutes()
	want := []string{"start", "departure", "pet", "arrival", "left behind", "in transit", "together", "pet moved"}
	if !slices.Equal(got, want) || r.commands.inFlight != 0 {
		t.Fatal(got)
	}
}

// TestPlayerCommandsLocalBacklog checks grant changes and reentrant input while blocked.
func TestPlayerCommandsLocalBacklog(t *testing.T) {
	ws := testWorkers(t)
	a, b := ws[0], ws[1]
	playerCommandSession(t, a, 17)
	if err := a.CreateEntity(person(1, -100), 17); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateEntity(person(2, 0), 17); err != nil {
		t.Fatal(err)
	}
	send := func(id int64, name string, lane PlayerCommandLane) {
		t.Helper()
		if err := a.RoutePlayerCommand(17, id, name, lane); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	a.SetPlayerCommandRouter(func(_ int64, _ Entity, v any) error {
		got = append(got, v.(string))
		return nil
	}, func(_ *Session, _ PlayerCommandLane, err error) {
		if !errors.Is(err, ErrPlayerCommandHandler) {
			t.Fatal(err)
		}
		// The remote order finished, but the pending prefix still comes first.
		got = append(got, "error")
		send(1, "from error hook", PlayerCommandOrdered)
	})
	send(1, "start", PlayerCommandStream)
	send(2, "missing handler", PlayerCommandOrdered)
	send(1, "stale grant", PlayerCommandStream)
	a.SetOwner(1, 18)
	a.SetOwner(1, 17)
	send(1, "fresh grant", PlayerCommandOrdered)
	send(1, "bypass", PlayerCommandUnordered)
	b.drainRequests()
	a.drainRoutes()
	if !slices.Equal(got, []string{"start", "bypass", "error", "fresh grant", "from error hook"}) {
		t.Fatal(got)
	}
}
