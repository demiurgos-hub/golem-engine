package golem

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
)

func playerCommandSession(t *testing.T, w *Worker, id int64) *sessionRoute {
	t.Helper()
	r := &sessionRoute{session: &Session{ID: id}}
	w.gateway.routes.Store(id, r)
	w.routeSession(r)
	return r
}

func TestPlayerCommandsPipelineRemoteOrders(t *testing.T) {
	for _, targets := range [][]int64{{2, 2}, {2, 3, 2, 3}} {
		t.Run(fmt.Sprint(targets), func(t *testing.T) {
			ws := testWorkers(t)
			a, c := ws[0], ws[2]
			r := playerCommandSession(t, a, 17)
			for i, w := range []*Worker{a, c, c} {
				if err := w.CreateEntity(person(int64(i+1), float64(w.id-1)*100), 17); err != nil {
					t.Fatal(err)
				}
			}
			var sent, executed int
			for _, w := range ws {
				w.SetPlayerCommandRouter(func(_ int64, _ Entity, v any) error {
					if v != executed {
						t.Fatalf("got input %v, want %d", v, executed)
					}
					executed++
					return nil
				}, func(_ *Session, _ PlayerCommandLane, err error) { t.Fatal(err) })
			}
			send := func(id int64) {
				t.Helper()
				if err := a.RoutePlayerCommand(17, id, sent, PlayerCommandLane(sent%2)); err != nil {
					t.Fatal(err)
				}
				sent++
			}
			for range 300 {
				for _, id := range targets {
					send(id)
				}
				send(1)
				c.drainRequests()
				if executed != sent-1 {
					t.Fatalf("remote run delivered %d of %d inputs before local move", executed, sent-1)
				}
				a.drainRoutes()
				if executed != sent || r.commands.inFlight != 0 {
					t.Fatalf("backlog after one round trip: executed %d of %d", executed, sent)
				}
			}
		})
	}
}

func TestPlayerCommandsPipelineSplitByHandoff(t *testing.T) {
	ws := testWorkers(t)
	a, b, c := ws[0], ws[1], ws[2]
	r := playerCommandSession(t, a, 17)
	for id := int64(1); id <= 2; id++ {
		if err := c.CreateEntity(person(id, 100), 17); err != nil {
			t.Fatal(err)
		}
	}
	var got []int
	for _, w := range ws {
		w.SetPlayerCommandRouter(func(_ int64, _ Entity, v any) error {
			got = append(got, v.(int))
			return nil
		}, func(_ *Session, _ PlayerCommandLane, err error) { t.Fatal(err) })
	}
	a.OnDisconnect(func(*Session) { got = append(got, 6) })
	for i, id := range []int64{1, 2, 1, 2, 0} {
		if err := a.RoutePlayerCommand(17, id, i+1, PlayerCommandLane(i%2)); err != nil {
			t.Fatal(err)
		}
	}
	moveMessageEntity(t, c, b, 2, 0)
	if err := a.RoutePlayerCommand(17, 2, 0, PlayerCommandUnordered); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.closed = true
	r.notifyLocked()
	r.mu.Unlock()
	// B has orders 2 and 4, and must still deliver unordered input.
	b.drainRequests()
	a.drainRoutes()
	if !slices.Equal(got, []int{0}) || c.TakeCommandQueueStats().Reserved != 4 {
		t.Fatal("lost order or reservation", got)
	}
	for i, w := range []*Worker{c, b, c} {
		w.drainRequests()
		a.drainRoutes()
		if !slices.Equal(got, []int{0, 1, 2, 3}[:i+2]) {
			t.Fatal("released a later input early", got)
		}
	}
	moveMessageEntity(t, b, c, 2, 100)
	c.drainRequests()
	a.drainRoutes()
	if !slices.Equal(got, []int{0, 1, 2, 3, 4, 5, 6}) || a.gateway.route(17) != nil || c.TakeCommandQueueStats().Reserved != 0 {
		t.Fatal("incomplete disconnect", got)
	}
}

func TestPlayerCommandsPipelineReportsErrorBeforeNextOrder(t *testing.T) {
	ws := testWorkers(t)
	a, b, c := ws[0], ws[1], ws[2]
	r := playerCommandSession(t, a, 17)
	if err := c.CreateEntity(person(1, 100), 17); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range ws {
		w.SetPlayerCommandRouter(func(_ int64, _ Entity, v any) error {
			if v == "missing" {
				return ErrPlayerCommandHandler
			}
			got = append(got, v.(string))
			return nil
		}, func(s *Session, lane PlayerCommandLane, err error) {
			if w != b || s != r.session || lane != PlayerCommandOrdered || !errors.Is(err, ErrPlayerCommandHandler) {
				t.Fatal("wrong error hook")
			}
			got = append(got, "error")
		})
	}
	for i, v := range []string{"missing", "next", "last"} {
		if err := a.RoutePlayerCommand(17, 1, v, PlayerCommandLane((i+1)%2)); err != nil {
			t.Fatal(err)
		}
	}
	c.drainRequests()
	c.drainRequests()
	if len(got) != 0 || c.TakeCommandQueueStats().Reserved != 2 {
		t.Fatal("passed an unreported failure", got)
	}
	a.unroute(17)
	b.routeSession(r)
	b.drainRoutes()
	c.drainRequests()
	b.drainRoutes()
	if !slices.Equal(got, []string{"error", "next", "last"}) || r.commands.inFlight != 0 || c.TakeCommandQueueStats().Reserved != 0 {
		t.Fatal(got)
	}
}

func TestPlayerCommandsAcrossGroupTransfers(t *testing.T) {
	ws := testWorkers(t)
	a, b, c := ws[0], ws[1], ws[2]
	r := playerCommandSession(t, a, 17)
	if err := a.SpawnAvatar(r.session, person(1, -100), AvatarOptions{}); err != nil {
		t.Fatal(err)
	}
	for i, w := range []*Worker{a, c, c} {
		if err := w.CreateEntity(person(int64(2+i), float64(w.id-1)*100), 17); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	if err := c.SetAuthorityGroup(3, 4); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range ws {
		w.SetPlayerCommandRouter(func(sender int64, target Entity, value any) error {
			id := int64(0)
			if target != nil {
				id = target.EntityID()
				if target.(*walkingEntity).srv != w.Server || w.AuthorityGeneration(id) == 0 {
					t.Fatal("wrong entity instance")
				}
			}
			if sender != 17 {
				t.Fatal(sender)
			}
			got = append(got, fmt.Sprintf("%d/%d/%v", w.id, id, value))
			return nil
		}, nil)
		w.OnDisconnect(func(sess *Session) {
			if _, ok := w.Avatar(sess.ID); !ok {
				t.Fatal("avatar removed before disconnect")
			}
			got = append(got, fmt.Sprintf("%d/disconnect", w.id))
		})
	}
	send := func(w *Worker, target int64, n int, lane PlayerCommandLane) {
		t.Helper()
		if err := w.RoutePlayerCommand(17, target, n, lane); err != nil {
			t.Fatal(err)
		}
	}
	send(a, 1, 1, PlayerCommandStream)
	send(a, 4, 2, PlayerCommandStream)
	send(a, 2, 3, PlayerCommandStream)
	send(a, 0, 4, PlayerCommandOrdered)
	send(a, 4, 5, PlayerCommandOrdered)
	send(a, 1, 6, PlayerCommandUnordered) // bypass the pending remote command
	send(a, 2, 7, PlayerCommandUnordered)
	if !slices.Equal(got, []string{"0/1/1", "0/1/6", "0/2/7"}) {
		t.Fatal(got)
	}
	moveMessageEntity(t, a, b, 1, 0)
	moveMessageEntity(t, c, a, 3, -100)
	moveMessageEntity(t, a, c, 3, 100)
	send(b, 1, 8, PlayerCommandOrdered)
	c.drainRequests()
	// Migrate twice with a completion waiting on the old route. No new
	// network input should be required to wake the new owner.
	moveMessageEntity(t, b, a, 1, -100)
	moveMessageEntity(t, a, b, 1, 0)
	a.drainRoutes()
	b.drainRoutes()
	send(b, 4, 9, PlayerCommandUnordered)
	r.mu.Lock()
	r.closed = true
	r.notifyLocked()
	r.mu.Unlock()
	b.drainRoutes()
	if b.gateway.route(17) != r || !slices.Equal(got[3:], []string{"2/4/2", "1/2/3", "1/0/4"}) {
		t.Fatal(got)
	}
	moveMessageEntity(t, b, a, 1, -100)
	c.drainRequests()
	a.drainRoutes()
	b.drainRoutes()
	if a.gateway.route(17) != nil || !slices.Equal(got[6:], []string{"2/4/5", "2/4/9", "0/1/8", "0/disconnect"}) {
		t.Fatal(got)
	}
}

func TestPlayerCommandsRejectStaleGrantsAndLifetimes(t *testing.T) {
	for _, test := range []string{"lost", "reacquired", "cleared", "replaced", "unchanged"} {
		t.Run(test, func(t *testing.T) {
			ws := testWorkers(t)
			a, c := ws[0], ws[2]
			r := playerCommandSession(t, a, 17)
			for id := int64(1); id <= 3; id++ {
				owner := int64(17)
				if id == 3 {
					owner = 42
				}
				if err := c.CreateEntity(person(id, 100), owner); err != nil {
					t.Fatal(err)
				}
			}
			var got []string
			for _, w := range ws {
				w.SetPlayerCommandRouter(func(_ int64, _ Entity, value any) error {
					got = append(got, value.(string))
					return nil
				}, func(_ *Session, _ PlayerCommandLane, err error) { t.Fatal(err) })
			}
			send := func(sender, entity int64, value string) {
				t.Helper()
				if err := a.RoutePlayerCommand(sender, entity, value, PlayerCommandStream); err != nil {
					t.Fatal(err)
				}
			}
			send(42, 3, "no such session")
			send(17, 3, "foreign")
			send(17, 99, "nonexistent")
			send(17, 1, "in flight")
			send(17, 3, "not yet owned")
			send(17, 2, "behind remote")
			send(17, 0, "tail")
			if len(r.commands.pending) != 1 || a.WorkerMessagingStats().Accepted != 2 {
				t.Fatal("admitted unauthorized command")
			}
			c.SetOwner(3, 17)
			for id := int64(1); id <= 2; id++ {
				switch test {
				case "lost":
					c.SetOwner(id, 42)
				case "reacquired":
					c.SetOwner(id, 42)
					c.SetOwner(id, 17)
				case "cleared":
					c.SetOwner(id, 0)
					c.SetOwner(id, 17)
				case "replaced":
					c.DeleteEntity(id)
					if err := c.CreateEntity(person(id, 100), 17); err != nil {
						t.Fatal(err)
					}
				case "unchanged":
					c.SetOwner(id, 17)
				}
			}
			for range 2 {
				c.drainRequests()
				a.drainRoutes()
			}
			want := []string{"tail"}
			if test == "unchanged" {
				want = []string{"in flight", "behind remote", "tail"}
			}
			if !slices.Equal(got, want) || r.commands.inFlight != 0 {
				t.Fatal(got)
			}
		})
	}
}

func TestPlayerCommandsBoardThenDrive(t *testing.T) {
	for _, mode := range []string{"immediate", "queued", "other session", "unordered", "failed", "replaced", "reacquired", "regranted in board", "moved"} {
		t.Run(mode, func(t *testing.T) {
			ws := testWorkers(t)
			a, b, c := ws[0], ws[1], ws[2]
			r := playerCommandSession(t, a, 17)
			playerCommandSession(t, a, 18)
			if err := c.CreateEntity(person(1, 100), 17); err != nil {
				t.Fatal(err)
			}
			if err := a.CreateEntity(person(2, -100)); err != nil {
				t.Fatal(err)
			}
			var driven []string
			var failures int
			for _, w := range ws {
				w.SetPlayerCommandRouter(func(sid int64, target Entity, v any) error {
					switch command := v.(string); command {
					case "board":
						if mode != "moved" && !w.SetOwner(2, sid) {
							t.Fatal("board failed")
						}
						if mode == "failed" {
							return ErrPlayerCommandHandler
						}
						if mode == "regranted in board" {
							w.SetOwner(2, 0)
							w.SetOwner(2, sid)
						}
					case "grant":
						w.SetOwner(2, 17)
					case "revoke":
						w.SetOwner(2, 18)
						w.SetOwner(2, 17)
					case "drive", "stop":
						if sid != 17 || target == nil || target.EntityID() != 2 || w != a {
							t.Fatal("wrong driver, vehicle or authority")
						}
						driven = append(driven, command)
					}
					return nil
				}, func(_ *Session, _ PlayerCommandLane, err error) {
					if !errors.Is(err, ErrPlayerCommandHandler) {
						t.Error(err)
					}
					failures++
				})
			}
			send := func(sid, target int64, value string, lane PlayerCommandLane) {
				t.Helper()
				if err := a.RoutePlayerCommand(sid, target, value, lane); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "immediate" {
				send(17, 1, "pet", PlayerCommandStream)
			}
			send(17, 0, "board", PlayerCommandStream)
			if mode == "reacquired" {
				send(17, 0, "revoke", PlayerCommandOrdered)
			}
			send(17, 2, "drive", PlayerCommandOrdered)
			send(17, 2, "stop", PlayerCommandStream)
			switch mode {
			case "other session":
				send(18, 0, "grant", PlayerCommandStream)
			case "unordered":
				send(17, 0, "grant", PlayerCommandUnordered)
			case "replaced":
				a.DeleteEntity(2)
				if err := a.CreateEntity(person(2, -100)); err != nil {
					t.Fatal(err)
				}
			case "moved":
				moveMessageEntity(t, a, b, 2, 0)
				b.SetOwner(2, 17)
			}
			c.drainRequests()
			a.drainRoutes()
			b.drainRequests()
			a.drainRoutes()
			var want []string
			if mode == "immediate" || mode == "queued" {
				want = []string{"drive", "stop"}
			}
			if !slices.Equal(driven, want) || (failures != 0) != (mode == "failed") {
				t.Fatal(driven, failures)
			}
			if r.commands.inFlight != 0 || r.commands.sessions != 0 || r.commands.ungranted != 0 || b.TakeCommandQueueStats().PeakPending != 0 {
				t.Fatal("unfinished commands or forwarded before authorization")
			}
		})
	}
}

func TestPlayerCommandsBackpressureAndMissingRouter(t *testing.T) {
	ws := testWorkers(t)
	a, b, c := ws[0], ws[1], ws[2]
	r := playerCommandSession(t, a, 17)
	if err := b.CreateEntity(person(1, 0), 17); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateEntity(person(2, 100), 17); err != nil {
		t.Fatal(err)
	}
	var got []int
	var failures []error
	a.SetPlayerCommandRouter(func(_ int64, _ Entity, value any) error {
		got = append(got, value.(int))
		return nil
	}, func(sess *Session, lane PlayerCommandLane, err error) {
		if sess != r.session || lane != PlayerCommandOrdered {
			t.Fatal("wrong error hook")
		}
		failures = append(failures, err)
	})
	for range workerMessageCapacity {
		if err := SendRequest(a, 2, 0, func(*Worker, Entity, int) {}); err != nil {
			t.Fatal(err)
		}
	}
	send := func(id int64, n int) error {
		return a.RoutePlayerCommand(17, id, n, PlayerCommandOrdered)
	}
	if err := send(2, 0); !errors.Is(err, ErrWorkerBusy) {
		t.Fatal(err)
	}
	for n := range playerCommandCapacity {
		id := int64(0)
		if n < 2 {
			id = int64(n + 1)
		}
		if err := send(id, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := send(0, -1); !errors.Is(err, ErrWorkerBusy) {
		t.Fatal(err)
	}
	b.drainRequests()
	if len(failures) != 0 || len(got) != 0 {
		t.Fatal("game callback ran on wrong Worker")
	}
	a.drainRoutes()
	if len(failures) != 2 || !errors.Is(failures[0], ErrPlayerCommandHandler) || !errors.Is(failures[1], ErrWorkerBusy) {
		t.Fatal(failures)
	}
	if len(got) != playerCommandCapacity-2 || got[0] != 2 || got[len(got)-1] != playerCommandCapacity-1 {
		t.Fatal(got)
	}
}

func TestPlayerCommandsConcurrentTransfers(t *testing.T) {
	ws := testWorkers(t)
	a, b, c := ws[0], ws[1], ws[2]
	playerCommandSession(t, b, 17)
	if err := a.CreateEntity(person(1, -100), 17); err != nil {
		t.Fatal(err)
	}
	var got int
	for _, w := range []*Worker{a, c} {
		w.SetPlayerCommandRouter(func(_ int64, _ Entity, _ any) error { got++; return nil }, nil)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for n := range playerCommandCapacity {
			if err := b.RoutePlayerCommand(17, 1, n, PlayerCommandUnordered); err != nil {
				t.Error(err)
			}
		}
	})
	for range 10 {
		moveMessageEntity(t, a, c, 1, 100)
		moveMessageEntity(t, c, a, 1, -100)
	}
	wg.Wait()
	a.drainRequests()
	b.drainRoutes()
	if got != playerCommandCapacity {
		t.Fatalf("%d deliveries across transfers", got)
	}
}

func TestPlayerCommandsIndependentSessions(t *testing.T) {
	ws := testWorkers(t)
	a, b, c := ws[0], ws[1], ws[2]
	r := playerCommandSession(t, a, 17)
	playerCommandSession(t, a, 18)
	if err := c.CreateEntity(person(1, 100), 17); err != nil {
		t.Fatal(err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	c.SetPlayerCommandRouter(func(int64, Entity, any) error {
		close(started)
		<-release
		return nil
	}, nil)
	var got []int
	for _, w := range ws[:2] {
		w.SetPlayerCommandRouter(func(_ int64, _ Entity, value any) error {
			got = append(got, value.(int))
			return nil
		}, nil)
	}
	if err := a.RoutePlayerCommand(17, 1, 0, PlayerCommandOrdered); err != nil {
		t.Fatal(err)
	}
	go func() {
		c.drainRequests()
		close(done)
	}()
	<-started
	for i, sender := range []int64{17, 18} {
		if err := a.RoutePlayerCommand(sender, 0, i, PlayerCommandStream); err != nil {
			t.Error(err)
		}
	}
	if !slices.Equal(got, []int{1}) {
		t.Error("unrelated session did not proceed", got)
	}
	a.unroute(17)
	close(release)
	<-done // completion arrives between unroute and routeSession
	b.routeSession(r)
	b.drainRoutes()
	if !slices.Equal(got, []int{1, 0}) {
		t.Fatal(got)
	}
}
