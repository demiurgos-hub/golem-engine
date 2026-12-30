package partition_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Workers 0 and 1 meet at x=0. Worker 2 has no shared edge with Worker 0.
func newRegions(t *testing.T, cfg golem.ServerConfig) *golem.Server {
	t.Helper()
	cfg.TickRate, cfg.CellSize = 50, 4
	s, err := golem.NewPartitionedServer(cfg, golem.PartitionConfig{
		Bounds: golem.Bounds{Min: golem.Point{X: -30, Y: -20}, Max: golem.Point{X: 90, Y: 20}},
		Sites:  []golem.Point{{X: -10}, {X: 10}, {X: 70}}, WorkerFOI: 12,
	})
	check(t, err)
	return s
}

func receive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var zero T
	return zero
}

func startGame(t *testing.T, s *golem.Server) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	done := make(chan error, 1)
	ready := make(chan struct{}, len(s.Workers()))
	for _, w := range s.Workers() {
		w.OnTickStart(func(tick uint64) {
			if tick == 1 {
				ready <- struct{}{}
			}
		})
	}
	go func() { done <- s.Run(ctx); cancel() }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("server stopped: %v", err)
		}
	})
	check(t, s.WaitReady(ctx))
	for range s.Workers() {
		receive(t, ctx, ready)
	}
	return ctx
}

// Perform tick-owned observations and mutations without borrowing a live world.
func onWorker(t *testing.T, ctx context.Context, w *golem.Worker, fn func()) {
	t.Helper()
	done := make(chan struct{})
	check(t, w.Post(func(*golem.Server) { defer close(done); fn() }))
	receive(t, ctx, done)
}

func waitOnWorker(t *testing.T, ctx context.Context, w *golem.Worker, ready func() bool) {
	t.Helper()
	var ok bool
	for !ok {
		onWorker(t, ctx, w, func() { ok = ready() })
	}
}

func teleport(t *testing.T, ctx context.Context, w *golem.Worker, id int64, target golem.TeleportTarget) error {
	t.Helper()
	var result <-chan error
	onWorker(t, ctx, w, func() { result = w.Teleport(id, target) })
	return receive(t, ctx, result)
}
