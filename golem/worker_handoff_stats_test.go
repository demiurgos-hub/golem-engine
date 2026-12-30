package golem

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestHandoffStatsWindow(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	if err := a.CreateEntity(person(1, -60)); err != nil {
		t.Fatal(err)
	}
	done := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 5}})
	a.departures[0].entity.start = time.Now().Add(-time.Minute)
	a.departures[0].started = a.departures[0].entity.start
	a.publishDepartures()
	if stats := a.TakeHandoffStats(); stats != (HandoffStats{}) {
		t.Fatalf("retry counted as completion: %+v", stats)
	}
	acceptGroup(t, b)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	src, dst := a.TakeHandoffStats(), b.TakeHandoffStats()
	if src.Completed != 1 || src.MaxLatency != src.Latency || src.MaxLatency < time.Minute || src.Batches != 0 {
		t.Fatalf("source: %+v", src)
	}
	if dst.Completed != 0 || dst.Batches != 1 || dst.Processing < dst.MaxProcessing || dst.MaxProcessing <= 0 {
		t.Fatalf("destination: %+v", dst)
	}
	if a.TakeHandoffStats() != (HandoffStats{}) || b.TakeHandoffStats() != (HandoffStats{}) {
		t.Fatal("prior window leaked into idle window")
	}
	if a.Stats().MaxHandoff < time.Minute || a.Stats().Transfers != 1 {
		t.Fatal("cumulative counters were reset")
	}
}

func TestHandoffAccountingReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		a, b := ws[0], ws[1]
		if err := a.CreateEntity(person(1, 0)); err != nil {
			t.Fatal(err)
		}
		b.AdmitTransfer(func(int64, Point) error { time.Sleep(3 * time.Millisecond); return ErrWorkerBusy })
		a.OnTransferReturn(func(Entity, WorkerID, error) { time.Sleep(2 * time.Millisecond) })
		teleport := func() {
			if err := a.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(*Worker, Entity, error) { time.Sleep(time.Millisecond) }); err != nil {
				t.Fatal(err)
			}
			a.publishDepartures()
		}
		teleport()
		b.drainArrivals(time.Second)
		a.settleEntities(false)
		a.drainTeleports()
		h, d := a.TakeHandoffStats(), b.TakeHandoffStats()
		if h.Restoration != 0 || h.Callbacks != 3*time.Millisecond || h.Rejected != 1 || h.Recalled != 0 || d.Installation != 0 || d.Callbacks != 3*time.Millisecond || h.Callbacks != a.Stats().Callbacks || a.Stats().Rejected != 1 {
			t.Fatal(h, d, a.Stats())
		}
		teleport()
		time.Sleep(11 * time.Second)
		a.settleEntities(false)
		a.drainTeleports()
		h = a.TakeHandoffStats()
		if h.Recalled != 1 || h.Rejected != 0 || a.Stats().Rejected != 1 || a.Stats().Recalled != 1 || h.Callbacks != 3*time.Millisecond || h.Restoration != 0 {
			t.Fatal(h, a.Stats())
		}
		teleport()
		if !b.arrivals.recall(a.departures[0], ErrAuthority) {
			t.Fatal("failed recall")
		}
		a.settleEntities(false)
		a.drainTeleports()
		b.arrivals.reserved.Store(maxTransfers)
		if err := <-a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}}); !errors.Is(err, ErrWorkerBusy) {
			t.Fatal(err)
		}
		if b.Stats().Refused != 1 || b.TakeHandoffStats().Refused != 1 || a.TakeHandoffStats().Rejected != 0 {
			t.Fatal("capacity counted as rejection")
		}
	})
}

func TestHandoffCommandDuringReturn(t *testing.T) {
	ws := scheduledWorkers(t, 2)
	a, b := ws[0], ws[1]
	if err := a.CreateEntity(person(1, 0)); err != nil {
		t.Fatal(err)
	}
	calls := 0
	RegisterEntityWorkerCommand(a, func(WorkerID, Entity, testEntityCommand) (any, error) { calls++; return nil, nil })
	RegisterEntityWorkerCommand(b, func(WorkerID, Entity, testWorkerCommand) (any, error) { t.Fatal("destination called"); return nil, nil })
	b.AdmitTransfer(func(int64, Point) error { return ErrWorkerBusy })
	a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
	a.publishDepartures()
	target := WorkerEntityTarget(1)
	if err := SendWorkerCommand(b, target, testEntityCommand{}); !errors.Is(err, ErrWorkerCommandHandler) {
		t.Fatal(err)
	}
	b.drainArrivals(time.Second)
	if err := SendWorkerCommand(b, target, testEntityCommand{}); err != nil {
		t.Fatal(err)
	}
	if err := SendWorkerCommand(b, target, testWorkerCommand{}); !errors.Is(err, ErrWorkerCommandHandler) {
		t.Fatal(err)
	}
	a.settleEntities(false)
	a.drainRequests()
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestHandoffDistinctPlayerMailboxes(t *testing.T) {
	ws := scheduledWorkers(t, 3)
	a, b, c := ws[0], ws[1], ws[2]
	r := bindTestRoute(c, 7)
	for i, w := range []*Worker{a, b} {
		id := int64(i + 1)
		if err := w.CreateEntity(person(id, float64(i*100)), 7); err != nil {
			t.Fatal(err)
		}
		w.Teleport(id, TeleportTarget{Position: p.Vec3{X: 200}})
		w.publishDepartures()
	}
	order := ""
	c.SetPlayerCommandRouter(func(_ int64, _ Entity, v any) error { order += v.(string); return nil }, nil)
	for i, id := range []int64{1, 1, 2} {
		if err := c.RoutePlayerCommand(7, id, string(rune('a'+i)), PlayerCommandStream); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.departures[0].mail) != 2 || len(b.departures[0].mail) != 0 || len(r.commands.pending) != 1 {
		t.Fatal("pipelined into distinct transit mailboxes")
	}
	for range 4 {
		driveWorker(t, c)
	}
	if order != "abc" {
		t.Fatal(order)
	}
}

func TestHandoffCompletionVisibleBeforeSettlement(t *testing.T) {
	ws := scheduledWorkers(t, 2)
	a, b := ws[0], ws[1]
	if err := a.CreateEntity(person(1, 0)); err != nil {
		t.Fatal(err)
	}
	called := false
	if err := a.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(_ *Worker, _ Entity, err error) {
		called = true
		if err != nil || a.Stats().Transfers != 1 {
			t.Error("landing invisible to completion", err, a.Stats())
		}
	}); err != nil {
		t.Fatal(err)
	}
	a.publishDepartures()
	b.drainArrivals(time.Second)
	stats := a.TakeHandoffStats()
	if !called || stats.Completed != 1 || a.Stats().LastHandoff != stats.Latency || b.Stats().Pending != 1 {
		t.Fatal(stats, a.Stats(), b.Stats())
	}
	a.settleEntities(false)
	if a.TakeHandoffStats().Completed != 0 || a.Stats().Transfers != 1 || b.Stats().Pending != 0 {
		t.Fatal("double counting")
	}
}
