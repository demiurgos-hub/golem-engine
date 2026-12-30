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
		busy := 14 * time.Millisecond
		if n == 8 {
			busy = 4 * time.Millisecond
		}
		for _, tc := range []struct {
			mode     string
			from, to int
		}{
			{"forward", 0, 1}, {"reverse", n - 1, 0}, {"both", 0, n - 1},
			{"stalled", 0, 1}, {"teleport-only", 0, 1}, {"session-only", 0, 1},
		} {
			t.Run(fmt.Sprintf("%d/%s", n, tc.mode), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { runContendedCallbacks(t, n, tc.from, tc.to, tc.mode, busy, 40) })
			})
		}
	}
	// Each pair starts half a period apart. The two destinations must
	// escape contention even when their site IDs have the same parity.
	for _, pair := range [][2]int{{0, 2}, {1, 3}} {
		for _, busy := range []time.Duration{15 * time.Millisecond, 18 * time.Millisecond} {
			t.Run(fmt.Sprintf("reciprocal/%d-%d/%s", pair[0], pair[1], busy), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { runContendedCallbacks(t, 4, pair[0], pair[1], "both", busy, 40) })
			})
		}
	}
}

func TestWorkerNarrowTransferWindows(t *testing.T) {
	for _, tc := range []struct {
		sites, from, to int
		mode            string
		busy            time.Duration
	}{
		{4, 1, 0, "reverse", 19400 * time.Microsecond},
		{8, 3, 0, "reverse", 19 * time.Millisecond},
		{8, 0, 1, "both", 18400 * time.Microsecond},
		{4, 0, 3, "both", 19400 * time.Microsecond},
		{4, 1, 2, "both", 19400 * time.Microsecond},
	} {
		t.Run(fmt.Sprintf("%d/%d-%d/%s/%v", tc.sites, tc.from, tc.to, tc.mode, tc.busy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runContendedCallbacks(t, tc.sites, tc.from, tc.to, tc.mode, tc.busy, 150)
			})
		})
	}
}

func TestWorkerRetryPreservesRemainingTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const period = 20 * time.Millisecond
		for _, left := range []time.Duration{600 * time.Microsecond, 0, -400 * time.Microsecond} {
			// A timer wake can be late even when the work fits in a tick.
			deadline := time.Now().Add(left - period)
			s := workerSchedule{peer: 1, adjust: true}
			advance := period - s.advance(0, period, deadline)
			if advance < 0 || advance > 7*max(0, left)/8 || left > 0 && advance == 0 {
				t.Errorf("advanced by %v with %v remaining", advance, left)
			}
		}
	})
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

func scheduledWorkers(t testing.TB, n int) []*Worker {
	t.Helper()
	cfg := PartitionConfig{Bounds: Bounds{Point{-50, -50}, Point{float64(n * 100), 50}}, WorkerFOI: 5}
	for i := range n {
		cfg.Sites = append(cfg.Sites, Point{X: float64(i * 100)})
	}
	s, err := NewPartitionedServer(ServerConfig{TickRate: 50, CellSize: 8}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range s.Workers() {
		w.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
	}
	return s.Workers()
}

func TestCanceledTeleportsReleaseDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		a, b := ws[0], ws[1]
		target := TeleportTarget{Position: p.Vec3{X: 100}}
		count := cap(b.transfers)
		var failed, landed int
		a.OnTick(func(float64, *Worker) {
			// Every destination tick overlaps the source. Fill the queue with
			// canceled offers, then send a new lifetime of the first ID.
			defer time.Sleep(14 * time.Millisecond)
			switch a.Tick() {
			case 2:
				for i := range count {
					id := int64(i + 1)
					if err := a.CreateEntity(person(id, 0)); err != nil {
						t.Error(err)
					}
					if err := a.TeleportOnTick(id, target, func(w *Worker, e Entity, err error) {
						if w != a || e != nil || !errors.Is(err, ErrAuthority) {
							t.Errorf("canceled teleport %d on %d: %v, %v", id, w.ID(), e, err)
						}
						failed++
					}); err != nil {
						t.Error(err)
					}
					a.DeleteEntity(id)
				}
				if err := a.CreateEntity(person(1, 0)); err != nil {
					t.Error(err)
				}
			case 5:
				if err := a.TeleportOnTick(1, target, func(w *Worker, e Entity, err error) {
					if w != b || e == nil || err != nil {
						t.Errorf("replacement on %d: %v, %v", w.ID(), e, err)
					}
					landed++
				}); err != nil {
					t.Error(err)
				}
			}
		})
		runScheduledWorkers(t, ws, time.Second)
		if failed != count || landed != 1 || b.Stats().Pending != 0 || len(a.outgoing) != 0 || a.teleportCount != 0 {
			t.Fatalf("canceled=%d landed=%d pending=%d outgoing=%d reserved=%d", failed, landed, b.Stats().Pending, len(a.outgoing), a.teleportCount)
		}
	})
}

func TestCanceledGroupOfferWhileSourceBusy(t *testing.T) {
	ws := testWorkers(t)
	a, b := ws[0], ws[2]
	groupPeople(t, a, 1, 2)
	if err := a.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	var calls int
	if err := a.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, e Entity, err error) {
		if w != a || e == nil || e.EntityID() != 1 || !errors.Is(err, ErrAuthority) {
			t.Fatal("canceled group", e, err)
		}
		calls++
	}); err != nil {
		t.Fatal(err)
	}
	acceptGroup(t, b)
	a.gate.Lock()
	a.DeleteEntity(2)
	b.acceptPending()
	a.gate.Unlock()
	if len(b.pending) != 0 || calls != 0 || b.Stats().Pending != 0 {
		t.Fatal("destination retained canceled group or completed it off tick")
	}
	driveWorker(t, a)
	if calls != 1 || a.teleportCount != 0 || len(a.outgoing) != 0 {
		t.Fatal("source did not settle canceled group")
	}
}

func TestCanceledGroupDuringHandoffBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 4)
		first, src, dst := ws[0], ws[1], ws[3]
		if err := first.CreateEntity(person(1, 0)); err != nil {
			t.Fatal(err)
		}
		for _, id := range []int64{2, 3} {
			if err := src.CreateEntity(person(id, 100)); err != nil {
				t.Fatal(err)
			}
		}
		if err := src.SetAuthorityGroup(2, 3); err != nil {
			t.Fatal(err)
		}
		target := TeleportTarget{Position: p.Vec3{X: 300}}
		var landed, canceled int
		src.OnTick(func(float64, *Worker) {
			switch src.Tick() {
			case 2:
				if err := src.TeleportOnTick(2, target, func(w *Worker, e Entity, err error) {
					if w != src || e == nil || e.EntityID() != 2 || !errors.Is(err, ErrAuthority) {
						t.Errorf("group result on %d: %v, %v", w.ID(), e, err)
					}
					canceled++
				}); err != nil {
					t.Error(err)
				}
			case 3:
				// Delete the follower 1 ms into the first landing callback.
				time.Sleep(11 * time.Millisecond)
				src.DeleteEntity(3)
				time.Sleep(3 * time.Millisecond)
				return
			}
			time.Sleep(14 * time.Millisecond)
		})
		first.OnTick(func(float64, *Worker) {
			if first.Tick() != 3 {
				return
			}
			if err := first.TeleportOnTick(1, target, func(w *Worker, e Entity, err error) {
				if w != dst || err != nil {
					t.Errorf("first landing on %d: %v", w.ID(), err)
				}
				if len(w.pending) != 1 {
					t.Error("group missing from the batch")
				}
				time.Sleep(2 * time.Millisecond)
				landed++
			}); err != nil {
				t.Error(err)
			}
		})
		runScheduledWorkers(t, ws, 200*time.Millisecond)
		stats := dst.Stats()
		if landed != 1 || canceled != 1 || stats.Pending != 0 || stats.Retries != 1 || dst.schedule.offset != 0 {
			t.Fatalf("landed=%d canceled=%d destination=%+v offset=%v", landed, canceled, stats, dst.schedule.offset)
		}
	})
}

func TestTeleportDuringAlternatingSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		a, b := ws[0], ws[1]
		if err := a.CreateEntity(&meshEntity{walkingEntity: person(1, 0)}); err != nil {
			t.Fatal(err)
		}
		var captures []<-chan capturedSnapshot
		var landed int
		a.OnTick(func(float64, *Worker) {
			if a.Tick() == 2 {
				err := a.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, e Entity, err error) {
					if w != b || err != nil {
						t.Errorf("landing on %d: %v", w.ID(), err)
						return
					}
					e.(*meshEntity).private--
					landed++
				})
				if err != nil {
					t.Error(err)
				}
			}
			// Request after the destination tick, before the source freezes.
			// Alternate a busy source with a split snapshot on the next tick.
			time.Sleep(12 * time.Millisecond)
			if a.Tick()%2 == 0 && a.Tick() <= 40 {
				captures = append(captures, queueMeshCapture(a.gateway.root))
			}
			time.Sleep(2 * time.Millisecond)
		})
		runScheduledWorkers(t, ws, 43*20*time.Millisecond)
		if len(captures) != 20 || landed != 1 || b.Stats().Pending != 0 {
			t.Fatalf("captures=%d landed=%d destination=%+v", len(captures), landed, b.Stats())
		}
		var arrived bool
		for i, ch := range captures {
			result := <-ch
			records, err := snapshot.Decode(result.data, "fp")
			if result.err != nil || err != nil || len(records) != 1 || records[0].EntityID != 1 {
				t.Fatal(i, records, result.err, err)
			}
			state := string(records[0].StateData)
			if state == "100 776" {
				arrived = true
			} else if arrived || state != "0 777" {
				t.Fatalf("save %d inconsistent position and fare %q", i, state)
			}
		}
		if !arrived {
			t.Fatal("teleport did not commit while captures continued")
		}
	})
}

func TestSnapshotDeferralPreservesSlotMiss(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%t", busy), func(t *testing.T) {
			ws := scheduledWorkers(t, 2)
			a, b := ws[0], ws[1]
			if err := a.CreateEntity(person(1, 0)); err != nil {
				t.Fatal(err)
			}
			if err := a.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(*Worker, Entity, error) {
				t.Error("crossed a partial snapshot")
			}); err != nil {
				t.Fatal(err)
			}
			a.gate.Lock()
			driveWorker(t, b)
			a.gate.Unlock()
			for range 2 {
				ch := queueMeshCapture(a.gateway.root)
				driveWorker(t, a)
				if busy {
					a.gate.Lock()
				}
				driveWorker(t, b)
				if busy {
					a.gate.Unlock()
				}
				if result := <-ch; result.err != nil || b.schedule.adjust {
					t.Fatal("split capture drove scheduling", result.err)
				}
				a.gateway.snapshots.writers.Wait()
			}
			driveWorker(t, a)
			a.gate.Lock()
			driveWorker(t, b)
			a.gate.Unlock()
			if !b.schedule.adjust {
				t.Fatal("lost preceding eligible miss")
			}
		})
	}
}

func TestBusySourcesDuringAlternatingSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 4)
		dst := ws[3]
		if err := dst.CreateEntity(&meshEntity{walkingEntity: person(4, 300)}); err != nil {
			t.Fatal(err)
		}
		var captures []<-chan capturedSnapshot
		results := make(chan int64, 18)
		for i, src := range ws[:3] {
			id := int64(i + 1)
			if err := src.CreateEntity(&meshEntity{walkingEntity: person(id, float64(i*100))}); err != nil {
				t.Fatal(err)
			}
			bindTestRoute(src, id+10)
			bindTestRoute(src, id+20)
			complete := func(w *Worker, got, want int64, err error) {
				if w != dst || got != want || err != nil {
					t.Errorf("transfer %d arrived as %d on %d: %v", want, got, w.ID(), err)
				}
				results <- want
			}
			src.OnTick(func(float64, *Worker) {
				if src.Tick() == 2 {
					if err := src.MoveSession(id+10, dst.ID(), func(w *Worker, s *Session, err error) {
						complete(w, s.ID, id+10, err)
					}); err != nil {
						t.Error(err)
					}
					if err := src.MoveSessionToEntity(id+20, 4, func(w *Worker, s *Session, err error) {
						complete(w, s.ID, id+20, err)
					}); err != nil {
						t.Error(err)
					}
					if err := src.TeleportOnTick(id, TeleportTarget{Position: p.Vec3{X: 300}}, func(w *Worker, e Entity, err error) {
						if e == nil {
							t.Errorf("missing entity %d: %v", id, err)
							return
						}
						e.(*meshEntity).private--
						complete(w, e.EntityID(), id, err)
					}); err != nil {
						t.Error(err)
					}
				}
				time.Sleep(16 * time.Millisecond)
				if i == 0 && src.Tick()%2 == 0 && src.Tick() <= 80 {
					captures = append(captures, queueMeshCapture(src.gateway.root))
				}
				time.Sleep(2 * time.Millisecond)
			})
		}
		dst.OnTick(func(float64, *Worker) {
			// Tick 3 defers all teleports for the save. Session moves from
			// those same busy sources remain eligible for a timing shift.
			if dst.Tick() == 3 && (!dst.schedule.adjust || dst.schedule.peer != 0) {
				t.Error("session contention did not select the lowest busy source")
			}
		})
		runScheduledWorkers(t, ws, 83*20*time.Millisecond)
		close(results)
		seen := map[int64]bool{}
		for id := range results {
			if seen[id] {
				t.Errorf("duplicate completion for %d", id)
			}
			seen[id] = true
		}
		if len(seen) != 9 || dst.Stats().Pending != 0 || len(captures) != 40 {
			t.Fatalf("completed=%v pending=%d saves=%d", seen, dst.Stats().Pending, len(captures))
		}
		arrived := map[int64]bool{}
		for i, ch := range captures {
			result := <-ch
			records, err := snapshot.Decode(result.data, "fp")
			if result.err != nil || err != nil || len(records) != 4 {
				t.Fatal(i, records, result.err, err)
			}
			for _, r := range records {
				if r.EntityID == 4 {
					continue
				}
				state := string(r.StateData)
				if state == "300 776" {
					arrived[r.EntityID] = true
				} else if arrived[r.EntityID] || state != fmt.Sprintf("%d 777", (r.EntityID-1)*100) {
					t.Fatalf("save %d entity %d inconsistent position and fare %q", i, r.EntityID, state)
				}
			}
		}
		if !arrived[1] || !arrived[2] || !arrived[3] {
			t.Fatalf("saved arrivals: %v", arrived)
		}
	})
}

func runScheduledWorkers(t *testing.T, ws []*Worker, duration time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	results := make(chan error, len(ws))
	for _, w := range ws {
		go func() { results <- w.run(ctx) }()
	}
	time.Sleep(duration)
	synctest.Wait()
	cancel()
	for range ws {
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
}

func runContendedCallbacks(t *testing.T, n, from, to int, direction string, busy time.Duration, ticks int) {
	const period = 20 * time.Millisecond
	ws := scheduledWorkers(t, n)
	start := time.Now()
	total := 0
	calls := make(chan string, 12)
	for i, w := range ws {
		source, dst := i == from, ws[to]
		if direction == "both" && i == to {
			source, dst = true, ws[from]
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
			// A priority handoff may consume part of this tick before the
			// start hook, or overrun it. Only the scheduled phase is bounded.
			offset := w.schedule.offset
			if w.handoffStats.PriorityWaits == 0 && w.handoffStats.SlotWaits == 0 {
				actual := time.Since(start) - period*time.Duration(tick) - period*time.Duration(i)/time.Duration(n)
				if actual != offset {
					t.Errorf("worker %d tick %d unexpected offset %v, scheduled %v", i, tick, actual, offset)
				}
			}
			if offset > period/2 || offset < -period/2 || offset-last > period/8 || last-offset > period/8 {
				t.Errorf("worker %d tick %d offset %v after %v", i, tick, offset, last)
			}
			if direction == "stalled" && (offset != 0 || w.handoffStats.PriorityWaits != 0) {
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
				time.Sleep(50 * period)
				return
			}
			time.Sleep(busy)
		})
	}
	runScheduledWorkers(t, ws, time.Duration(ticks)*period)
	if direction == "stalled" {
		total = 0
	}
	if ws[1].progress.tick.Load() < uint64(ticks-3) {
		t.Errorf("healthy worker stopped")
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
