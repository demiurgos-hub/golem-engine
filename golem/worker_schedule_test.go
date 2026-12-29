package golem

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func TestWorkerContendedCallbacks(t *testing.T) {
	for _, n := range []int{2, 8} {
		for _, direction := range []string{"forward", "reverse", "both", "stalled", "teleport-only", "session-only"} {
			t.Run(fmt.Sprintf("%d/%s", n, direction), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { runContendedCallbacks(t, n, direction) })
			})
		}
	}
}

func TestPendingCallbacksShutdown(t *testing.T) {
	ws := testWorkers(t)
	a, b := ws[0], ws[2]
	s := a.gateway.root
	for i := int64(1); i <= 3; i++ {
		if err := a.CreateEntity(&meshEntity{walkingEntity: person(i, -100)}); err != nil {
			t.Fatal(err)
		}
	}
	bindTestRoute(a, 11)
	if err := a.MoveSession(11, b.id, func(*Worker, *Session, error) { t.Error("move callback") }); err != nil {
		t.Fatal(err)
	}
	done := func(*Worker, Entity, error) { t.Error("teleport callback") }
	for i, x := range []float32{-90, 100, 100} {
		if err := a.TeleportOnTick(int64(i+1), TeleportTarget{Position: p.Vec3{X: x}}, done); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			b.AdmitTransfer(func(int64, Point) error { return ErrAuthority })
			b.pending[<-b.transfers] = true
			b.acceptHandoffs(true)
		}
	}
	s.gateway.shutdown()
	if len(a.outgoing) != 0 || a.teleportCount != 0 || len(a.teleports) != 0 || s.gateway.moves.active.Load() || len(b.transfers) != 0 {
		t.Error("shutdown leaked a reservation")
	}
	data, err := s.CaptureSnapshot("fp")
	if err != nil {
		t.Fatal(err)
	}
	records, err := snapshot.Decode(data, "fp")
	if err != nil || len(records) != 3 {
		t.Fatal(records, err)
	}
	for _, r := range records {
		if string(r.StateData) != "-100 777" {
			t.Fatal("uncommitted landing in final save", r)
		}
	}
}

func TestTeleportInvalidOrdinaryTarget(t *testing.T) {
	w := NewServer(ServerConfig{}).Worker()
	if err := w.CreateEntity(person(1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := w.TeleportOnTick(1, TeleportTarget{Placement: PhysicsPlacementPolicy{MaxPenetration: -1}}, func(*Worker, Entity, error) { t.Error("invalid callback") }); !errors.Is(err, p.ErrInvalid) {
		t.Fatal(err)
	}
	driveWorker(t, w)
}

func runContendedCallbacks(t *testing.T, n int, direction string) {
	const period = 20 * time.Millisecond
	cfg := PartitionConfig{Bounds: Bounds{Point{-50, -50}, Point{float64(n * 100), 50}}, WorkerFOI: 5}
	for i := range n {
		cfg.Sites = append(cfg.Sites, Point{X: float64(i * 100)})
	}
	s, err := NewPartitionedServer(ServerConfig{TickRate: 50, CellSize: 8}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ws := s.Workers()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := time.Now()
	total := 0
	calls := make(chan string, 12)
	for i, w := range ws {
		w.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
		// The last site starts just before site zero on the next period.
		source := i == 0 && direction != "reverse" || i == n-1 && (direction == "reverse" || direction == "both")
		dst := ws[(i+1)%n]
		if direction == "both" && i == 0 {
			dst = ws[n-1]
		}
		id := int64(10*i + 1)
		x := float64(i * 100)
		if err := w.CreateEntity(person(id, x)); err != nil {
			t.Fatal(err)
		}
		if source {
			if direction != "teleport-only" {
				total += 2
				bindTestRoute(w, id+1)
				bindTestRoute(w, id+2)
			}
			if direction != "session-only" {
				total++
			}
		}
		var last time.Duration
		w.OnTickStart(func(tick uint64) {
			offset := time.Since(start) - period*time.Duration(tick) - period*time.Duration(i)/time.Duration(n)
			if offset > period/2 || offset < -period/2 || offset-last > period/8 || last-offset > period/8 {
				t.Errorf("worker %d tick %d offset %v after %v", i, tick, offset, last)
			}
			if direction == "stalled" && offset != 0 {
				t.Errorf("shifted for stalled peer %v", offset)
			}
			last = offset
		})
		w.OnTick(func(dt float64, _ *Worker) {
			if dt != period.Seconds() {
				t.Errorf("dt %v", dt)
			}
			if !source {
				return
			}
			if w.Tick() == 2 {
				finish := func(target *Worker, kind string, err error) {
					if target != dst || err != nil {
						t.Errorf("%s to %d: %v", kind, target.ID(), err)
					}
					calls <- fmt.Sprint(i, kind)
				}
				if direction != "teleport-only" {
					targetID := int64(dst.id)*10 + 1
					// A stationary login target is independent of the two travelling leads.
					if err := w.MoveSession(id+1, dst.id, func(d *Worker, _ *Session, err error) { finish(d, "move", err) }); err != nil {
						t.Error(err)
					}
					if err := w.MoveSessionToEntity(id+2, targetID, func(d *Worker, _ *Session, err error) { finish(d, "login", err) }); err != nil {
						t.Error(err)
					}
				}
				if direction != "session-only" {
					if err := w.CreateEntity(person(id+3, x)); err != nil {
						t.Error(err)
					}
					if err := w.TeleportOnTick(id+3, TeleportTarget{Position: p.Vec3{X: float32(dst.id * 100)}}, func(d *Worker, _ Entity, err error) { finish(d, "jump", err) }); err != nil {
						t.Error(err)
					}
				}
			}
			if direction == "stalled" && w.Tick() == 2 {
				<-ctx.Done()
				return
			}
			busy := 14 * time.Millisecond
			if n == 8 {
				busy = 4 * time.Millisecond
			}
			time.Sleep(busy)
		})
	}
	results := make(chan error, n)
	for _, w := range ws {
		go func() { results <- w.run(ctx) }()
	}
	time.Sleep(40 * period)
	synctest.Wait()
	if direction == "stalled" {
		total = 0
	}
	if ws[1].progress.tick.Load() < 37 {
		t.Errorf("healthy worker stopped")
	}
	cancel()
	for range ws {
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
	close(calls)
	seen := map[string]bool{}
	for call := range calls {
		if seen[call] {
			t.Errorf("duplicate %s", call)
		}
		seen[call] = true
	}
	if len(seen) != total {
		t.Fatalf("got %v, want %d callbacks", seen, total)
	}
}
