package host

import (
	"context"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
)

func TestWorkerStallReadiness(t *testing.T) {
	for _, phase := range []string{"startup", "simulation", "end"} {
		first := phase == "startup"
		srv, err := golem.NewPartitionedServer(golem.ServerConfig{TickRate: 150, CellSize: 5}, golem.PartitionConfig{Bounds: golem.Bounds{Min: golem.Point{X: -20, Y: -10}, Max: golem.Point{X: 20, Y: 10}}, Sites: []golem.Point{{X: -5}, {X: 5}}, WorkerFOI: 5})
		if err != nil {
			t.Fatal(err)
		}
		ws := srv.Workers()
		if !ws[1].LastTickCompleted().IsZero() {
			t.Fatal("initial timestamp")
		}
		block, release := make(chan struct{}), make(chan struct{})
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		stall := func() {
			close(block)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		if first {
			ws[1].OnTickStart(func(tick uint64) {
				if tick == 1 {
					stall()
				}
			})
		} else if phase == "simulation" {
			ws[1].OnTick(func(_ float64, w *golem.Worker) {
				if w.Tick() == 2 {
					stall()
				}
			})
		} else {
			ws[1].OnTickEnd(func(tick uint64, _ time.Duration) {
				if tick == 2 {
					stall()
				}
			})
		}
		a, _ := newTestAdmin(t, AdminOptions{WorkerStallTimeout: 80 * time.Millisecond, Snapshot: func(context.Context) error { t.Error("snapshot on stalled server"); return nil }}, srv)
		a.ready.Store(true)
		done := make(chan error, 1)
		go func() { done <- srv.Run(ctx) }()
		select {
		case <-block:
		case <-ctx.Done():
			cancel()
			t.Fatal(ctx.Err())
		}
		before := ws[0].TickStats().Tick
		waitFor(t, "stalled", func() bool { return serveAdmin(t, a, "GET", "/ready", "").body["reason"] == "worker_stalled" })
		resp := serveAdmin(t, a, "GET", "/ready", "")
		bad := resp.body["stalled_workers"].([]any)
		if resp.status != 503 || len(bad) != 1 || bad[0].(map[string]any)["id"] != float64(1) || ws[0].TickStats().Tick <= before {
			t.Fatal(resp.raw)
		}
		h := srv.WorkerHealth(80 * time.Millisecond)[1]
		if !h.Stalled || first != (h.Tick == 0) || first != h.LastTickCompleted.IsZero() {
			t.Fatal(h)
		}
		if serveAdmin(t, a, "GET", "/live", "").status != 200 || serveAdmin(t, a, "POST", "/snapshot", "").status != 503 {
			t.Fatal("wrong health gates")
		}
		close(release)
		waitFor(t, "recovered", func() bool { return serveAdmin(t, a, "GET", "/ready", "").status == 200 })
		cancel()
		<-done
	}
}

func TestOrdinaryWorkerStallReadiness(t *testing.T) {
	srv := golem.NewServer(golem.ServerConfig{TickRate: 150})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	blocked, resume := make(chan struct{}), make(chan struct{})
	srv.OnTickEnd(func(tick uint64, _ time.Duration) {
		if tick == 2 {
			close(blocked)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
	})
	admin, _ := newTestAdmin(t, AdminOptions{WorkerStallTimeout: 80 * time.Millisecond, Snapshot: func(context.Context) error { t.Error("snapshot during stall"); return nil }}, srv)
	admin.ready.Store(true)
	plain, _ := newTestAdmin(t, AdminOptions{}, srv)
	plain.ready.Store(true)
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waitFor(t, "ordinary stall", func() bool { return serveAdmin(t, admin, "GET", "/ready", "").body["reason"] == "worker_stalled" })
	stats := serveAdmin(t, admin, "GET", "/stats", "")
	workers := stats.body["workers"].([]any)
	w := workers[0].(map[string]any)
	if len(workers) != 1 || w["id"] != float64(0) || w["tick"] != float64(1) || w["stalled"] != true || w["age_ms"].(float64) < 80 {
		t.Fatal(stats.raw)
	}
	if serveAdmin(t, plain, "GET", "/ready", "").status != 200 || serveAdmin(t, admin, "GET", "/live", "").status != 200 || serveAdmin(t, admin, "GET", "/ready", "").status != 503 || serveAdmin(t, admin, "POST", "/snapshot", "").status != 503 {
		t.Fatal("wrong stall gates")
	}
	close(resume)
	waitFor(t, "ordinary recovery", func() bool { return serveAdmin(t, admin, "GET", "/ready", "").status == 200 })
}
