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

func TestPriorityTransferUnderLoad(t *testing.T) {
	for _, tc := range []struct {
		source, destination time.Duration
	}{
		{8 * time.Millisecond, 19800 * time.Microsecond},
		{8 * time.Millisecond, 20 * time.Millisecond},
		{8 * time.Millisecond, 40 * time.Millisecond},
		{21 * time.Millisecond, 8 * time.Millisecond},
		{21 * time.Millisecond, 21 * time.Millisecond},
		{100 * time.Millisecond, 8 * time.Millisecond},
	} {
		t.Run(fmt.Sprintf("%v-to-%v", tc.source, tc.destination), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ws := scheduledWorkers(t, 8)
				src, dst := ws[6], ws[1]
				if err := src.CreateEntity(person(1, 600)); err != nil {
					t.Fatal(err)
				}
				if err := dst.CreateEntity(person(2, 100)); err != nil {
					t.Fatal(err)
				}
				bindTestRoute(src, 11)
				bindTestRoute(src, 12)
				var calls [3]int
				var started time.Time
				var latest, maxWall time.Duration
				finish := func(i int, w *Worker, err error) {
					if err != nil || w != dst || w.Tick() == 0 {
						t.Errorf("wrong completion on %d: %v", w.ID(), err)
						return
					}
					calls[i]++
					latest = max(latest, time.Since(started))
				}
				src.OnTick(func(dt float64, _ *Worker) {
					if dt != .02 {
						t.Error("changed source step", dt)
					}
					if src.Tick() == 2 {
						started = time.Now()
						if err := src.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, e Entity, err error) {
							if e == nil || e.EntityID() != 1 {
								t.Error("lost lead")
							}
							finish(0, w, err)
						}); err != nil {
							t.Error(err)
						}
						if err := src.MoveSession(11, dst.ID(), func(w *Worker, _ *Session, err error) { finish(1, w, err) }); err != nil {
							t.Error(err)
						}
						if err := src.MoveSessionToEntity(12, 2, func(w *Worker, _ *Session, err error) { finish(2, w, err) }); err != nil {
							t.Error(err)
						}
					}
					time.Sleep(tc.source)
				})
				dst.OnTick(func(dt float64, _ *Worker) {
					if dt != .02 {
						t.Error("changed destination step", dt)
					}
					time.Sleep(tc.destination)
				})
				dst.OnTickEnd(func(_ uint64, wall time.Duration) { maxWall = max(maxWall, wall) })
				runScheduledWorkers(t, ws, 2*time.Second)
				stats := dst.TakeHandoffStats()
				t.Logf("last callback %v, priority waits %d, max wait %v, longest tick %v", latest, stats.PriorityWaits, stats.MaxPriorityWait, maxWall)
				if calls != [3]int{1, 1, 1} || dst.Stats().Pending != 0 || src.gateway.moves.active.Load() || src.teleportCount != 0 || dst.AuthorityGeneration(1) == 0 {
					t.Fatalf("calls=%v pending=%d stats=%+v", calls, dst.Stats().Pending, stats)
				}
				if stats.PriorityWaits == 0 || stats.MaxPriorityWait > 40*time.Millisecond || maxWall != tc.destination+stats.MaxPriorityWait || dst.TakeHandoffStats() != (HandoffStats{}) {
					t.Errorf("incorrect wait accounting, max tick %v: %+v", maxWall, stats)
				}
				if tc.source <= 21*time.Millisecond && latest > 180*time.Millisecond {
					t.Errorf("late completion %v", latest)
				}
				if ws[0].Tick() < 99 {
					t.Error("unrelated worker lost cadence")
				}
				checkTransferSlots(t, ws)
			})
		})
	}
}

func checkTransferSlots(t *testing.T, ws []*Worker) {
	t.Helper()
	for _, w := range ws {
		if w.pair.Load() != nil || !w.gate.TryLock() {
			t.Fatalf("Worker %d retained a priority turn or execution slot", w.ID())
		}
		w.gate.Unlock()
	}
}

func TestPriorityOrdinaryTransfers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		for id := int64(1); id <= 3; id++ {
			if err := src.CreateEntity(person(id, 0)); err != nil {
				t.Fatal(err)
			}
		}
		if err := src.SetAuthorityGroup(1, 2); err != nil {
			t.Fatal(err)
		}
		var result <-chan error
		src.OnTick(func(float64, *Worker) {
			if src.Tick() == 2 {
				result = src.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
				e, _ := src.Get(3)
				e.(*walkingEntity).SetPosition(100, 0)
			}
			time.Sleep(21 * time.Millisecond)
		})
		runScheduledWorkers(t, ws, 500*time.Millisecond)
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("ordinary teleport starved")
		}
		for id := int64(1); id <= 3; id++ {
			if dst.AuthorityGeneration(id) == 0 {
				t.Error("missing arrival", id)
			}
		}
		if dst.Stats().Pending != 0 || src.Stats().Transfers != 2 || dst.TakeHandoffStats().PriorityWaits == 0 {
			t.Fatal(src.Stats(), dst.Stats())
		}
		checkTransferSlots(t, ws)
	})
}

func TestPriorityTransferCycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 8)
		calls := make(chan int64, 128)
		for i, src := range ws {
			src.OnTick(func(float64, *Worker) {
				if src.Tick() == 2 {
					for j, dst := range ws {
						if i == j {
							continue
						}
						id := int64(1 + i*len(ws) + j)
						if err := src.CreateEntity(person(id, float64(i*100))); err != nil {
							t.Error(err)
							continue
						}
						if err := src.TeleportOnTick(id, TeleportTarget{Position: p.Vec3{X: float32(j * 100)}}, func(w *Worker, e Entity, err error) {
							if err != nil || w != dst || e == nil || e.EntityID() != id {
								t.Errorf("arrival of %d on %d: %v", id, w.ID(), err)
							}
							calls <- id
						}); err != nil {
							t.Error(err)
						}
					}
				}
				time.Sleep(21 * time.Millisecond)
			})
		}
		runScheduledWorkers(t, ws, 2*time.Second)
		close(calls)
		seen := map[int64]bool{}
		for id := range calls {
			if seen[id] {
				t.Errorf("duplicate %d", id)
			}
			seen[id] = true
		}
		if len(seen) != 56 {
			t.Errorf("only %d of 56 callbacks", len(seen))
		}
		for _, w := range ws {
			if w.Tick() < 60 || w.Stats().Pending != 0 || w.TakeHandoffStats().PriorityMisses != 0 {
				t.Errorf("Worker %d tick %d, stats %+v", w.ID(), w.Tick(), w.Stats())
			}
		}
		checkTransferSlots(t, ws)
	})
}

func TestPriorityBeyondWaitLimit(t *testing.T) {
	// Equal timeouts used to keep two 80 ms Workers in lockstep. Unequal
	// workloads can also repeat the same overlap in either direction.
	for _, loads := range [][2]int{{80, 80}, {100, 80}, {80, 100}, {150, 180}, {180, 150}} {
		t.Run(fmt.Sprint(loads), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ws := scheduledWorkers(t, 2)
				for i, src := range ws {
					dst := ws[1-i]
					bindTestRoute(src, int64(i+1))
					src.OnTick(func(float64, *Worker) {
						if src.Tick() == 3 {
							err := src.MoveSession(int64(i+1), dst.ID(), func(w *Worker, _ *Session, err error) {
								if w != dst || err != nil {
									t.Errorf("move to %d on %d: %v", dst.ID(), w.ID(), err)
								}
							})
							if err != nil {
								t.Error(err)
							}
						}
						time.Sleep(time.Duration(loads[i]) * time.Millisecond)
					})
				}
				runScheduledWorkers(t, ws, 15*time.Second)
				for i, w := range ws {
					if w.localSessions[int64(2-i)] == nil || w.TakeHandoffStats().MaxPriorityWait > 40*time.Millisecond {
						t.Errorf("Worker %d missed a move or exceeded its wait limit", i)
					}
				}
				checkTransferSlots(t, ws)
			})
		})
	}
}

func TestPriorityWaitStallAndShutdown(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ws := scheduledWorkers(t, 2)
				src, dst := ws[0], ws[1]
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				dst.schedule.stop = ctx.Done()
				src.gate.Lock()
				for id := int64(1); id <= 32; id++ {
					bindTestRoute(src, id)
					if err := src.MoveSession(id, 1, func(*Worker, *Session, error) { t.Error("unexpected completion") }); err != nil {
						t.Fatal(err)
					}
				}
				driveWorker(t, dst)
				src.progress.record(1)
				driveWorker(t, dst)
				if dst.handoffStats.PriorityWaits != 0 {
					t.Fatal("promoted during the nonblocking retries")
				}
				if stop {
					time.AfterFunc(3*time.Millisecond, cancel)
				}
				for range 10 {
					driveWorker(t, dst)
				}
				stats := dst.TakeHandoffStats()
				want := 40 * time.Millisecond
				if stop {
					want = 3 * time.Millisecond
				}
				if stats.PriorityWaits != 1 || stats.PriorityMisses != 1 || stats.PriorityWait != want {
					t.Errorf("waited repeatedly on a stalled peer: %+v", stats)
				}
				src.gate.Unlock()
				src.gateway.shutdown()
				if src.gateway.moves.active.Load() {
					t.Fatal("moves survived shutdown")
				}
				checkTransferSlots(t, ws)
			})
		})
	}
}

func TestPriorityWaitBudgetAcrossPhases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 3)
		a, b, dst := ws[0], ws[1], ws[2]
		dst.config.TickRate = 10
		dst.schedule.stop = t.Context().Done()
		sendTestTeleport(t, a, dst, 1, func() { t.Error("unexpected landing") })
		bindTestRoute(b, 2)
		if err := b.MoveSession(2, dst.id, func(*Worker, *Session, error) { t.Error("unexpected login") }); err != nil {
			t.Fatal(err)
		}
		a.gate.Lock()
		b.gate.Lock()
		driveWorker(t, dst)
		a.progress.record(1)
		b.progress.record(1)
		driveWorker(t, dst)
		driveWorker(t, dst)
		if stats := dst.TakeHandoffStats(); stats.PriorityWaits != 1 || stats.PriorityWait != 100*time.Millisecond {
			t.Fatalf("teleport and login did not share one capped wait: %+v", stats)
		}
		driveWorker(t, dst)
		if stats := dst.TakeHandoffStats(); stats.PriorityWaits != 1 || stats.PriorityWait != 100*time.Millisecond {
			t.Fatalf("second source did not get the next tick: %+v", stats)
		}
		a.gate.Unlock()
		b.gate.Unlock()
		checkTransferSlots(t, ws)
	})
}

func TestPriorityTurnGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		for _, delay := range []time.Duration{500 * time.Microsecond, 3 * time.Millisecond} {
			turn := dst.reserveTransferTurn(src)
			if turn == nil {
				t.Fatal("missing turn")
			}
			turn.granted.Store(true)
			start := time.Now()
			go func() {
				time.Sleep(delay)
				dst.finishTransferTurn()
			}()
			src.lockExecutionSlot()
			if elapsed := time.Since(start); elapsed != min(delay, time.Millisecond) {
				t.Errorf("source resumed after %v for %v batch", elapsed, delay)
			}
			src.gate.Unlock()
			time.Sleep(delay)
			checkTransferSlots(t, ws)
		}
	})
}

func TestPriorityReciprocalWaitLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		for _, w := range ws {
			w.progress.record(2)
			w.tickStats.record(2, 100*time.Millisecond, 20*time.Millisecond, 50)
			w.schedule.timeouts = make([]transferTimeout, 2)
			w.schedule.timeouts[1-w.id].progress = 1
		}
		var seen [2]bool
		for tick := uint64(3); tick <= 18; tick++ {
			var limits [2]time.Duration
			for i, w := range ws {
				w.tick = tick
				limits[i] = w.retryLimit(ws[1-i])
				if limits[i] <= 0 || limits[i] > 40*time.Millisecond {
					t.Fatal(limits[i])
				}
			}
			if (limits[0] >= 20*time.Millisecond) == (limits[1] >= 20*time.Millisecond) {
				t.Fatalf("reciprocal waits in same half: %v", limits)
			}
			if limits[0] > limits[1] {
				seen[0] = true
			} else {
				seen[1] = true
			}
		}
		if !seen[0] || !seen[1] {
			t.Error("waits never exchanged halves")
		}
	})
}

func TestPriorityOverdueTickAdmitsQueuedOffers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		dst.gate.Lock()
		go func() { done <- dst.run(ctx) }()
		// The first timer has fired and its loop is blocked taking the slot.
		// Offers arriving now cannot be picked by the outer select.
		time.Sleep(45 * time.Millisecond)
		synctest.Wait()
		var landed int
		for id := int64(1); id <= 8; id++ {
			sendTestTeleport(t, src, dst, id, func() { landed++ })
		}
		dst.gate.Unlock()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if landed != 8 || dst.Tick() != 1 || dst.Stats().Pending != 0 {
			t.Errorf("landed %d on tick %d", landed, dst.Tick())
		}
	})
}

func TestPriorityWaitRechecksCapture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		if err := src.CreateEntity(&meshEntity{walkingEntity: person(1, 0)}); err != nil {
			t.Fatal(err)
		}
		dst.schedule.stop = t.Context().Done()
		calls := 0
		if err := src.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, e Entity, err error) {
			if err != nil || w != dst || e == nil {
				t.Error("landing failed", err)
			}
			calls++
		}); err != nil {
			t.Fatal(err)
		}
		src.gate.Lock()
		driveWorker(t, dst)
		driveWorker(t, src)
		driveWorker(t, dst)
		var save <-chan capturedSnapshot
		go func() {
			time.Sleep(time.Millisecond)
			save = queueMeshCapture(src.gateway.root)
			driveWorker(t, src)
			src.gate.Unlock()
		}()
		driveWorker(t, dst)
		synctest.Wait()
		if stats := dst.TakeHandoffStats(); calls != 0 || len(dst.pending) != 1 || src.AuthorityGeneration(1) == 0 || stats.PriorityWaits != 1 {
			t.Fatalf("crossed a partial snapshot or lost the offer, calls=%d pending=%d stats=%+v", calls, len(dst.pending), stats)
		}
		result := <-save
		records, err := snapshot.Decode(result.data, "fp")
		if result.err != nil || err != nil || len(records) != 1 || string(records[0].StateData) != "0 777" {
			t.Fatal(records, err, result.err)
		}
		driveWorker(t, dst)
		if calls != 1 {
			t.Fatal("deferred offer did not land")
		}
		checkTransferSlots(t, ws)
	})
}

func TestPrioritySlowCompletionReleasesSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		bindTestRoute(src, 7)
		calls := 0
		src.OnTick(func(float64, *Worker) {
			if src.Tick() == 2 {
				err := src.MoveSession(7, 1, func(w *Worker, _ *Session, err error) {
					if w != dst || err != nil || dst.handoffStats.PriorityWaits != 1 {
						t.Error("expected priority arrival", err)
					}
					calls++
					before := src.progress.tick.Load()
					time.Sleep(100 * time.Millisecond)
					if src.progress.tick.Load() < before+4 {
						t.Error("source waited for slow completion")
					}
				})
				if err != nil {
					t.Error(err)
				}
			}
			time.Sleep(21 * time.Millisecond)
		})
		runScheduledWorkers(t, ws, 400*time.Millisecond)
		if calls != 1 || src.TakeHandoffStats().MaxSlotWait > time.Millisecond {
			t.Error("source yield exceeded grace period", calls)
		}
		checkTransferSlots(t, ws)
	})
}

func TestPriorityWaitCanceledLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		if err := src.CreateEntity(person(1, 0)); err != nil {
			t.Fatal(err)
		}
		dst.schedule.stop = t.Context().Done()
		calls := 0
		if err := src.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, e Entity, err error) {
			if w != src || e != nil || !errors.Is(err, ErrAuthority) {
				t.Error("canceled delivery", w.ID(), e, err)
			}
			calls++
		}); err != nil {
			t.Fatal(err)
		}
		src.gate.Lock()
		driveWorker(t, dst)
		driveWorker(t, src)
		driveWorker(t, dst)
		go func() {
			time.Sleep(time.Millisecond)
			src.DeleteEntity(1)
			if err := src.CreateEntity(person(1, 0)); err != nil {
				t.Error(err)
			}
			src.gate.Unlock()
		}()
		driveWorker(t, dst)
		if calls != 0 || len(dst.pending) != 0 || dst.TakeHandoffStats().PriorityWaits != 1 {
			t.Error("stale offer on destination")
		}
		driveWorker(t, src)
		if calls != 1 || src.teleportCount != 0 || src.AuthorityGeneration(1) == 0 {
			t.Fatal("replacement moved or reservation leaked")
		}
		checkTransferSlots(t, ws)
	})
}

func TestDisconnectedMoveDoesNotAdjust(t *testing.T) {
	for _, follow := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ws := scheduledWorkers(t, 2)
			src, dst := ws[0], ws[1]
			r := bindTestRoute(src, 7)
			if err := dst.CreateEntity(person(1, 100)); err != nil {
				t.Fatal(err)
			}
			calls := 0
			cb := func(w *Worker, s *Session, err error) {
				if w != src || s.ID != 7 || !errors.Is(err, ErrWorkerUnavailable) {
					t.Errorf("unexpected cancellation on %d: %v", w.ID(), err)
				}
				calls++
			}
			src.OnTick(func(float64, *Worker) {
				if src.Tick() == 2 {
					var err error
					if follow {
						err = src.MoveSessionToEntity(7, 1, cb)
					} else {
						err = src.MoveSession(7, 1, cb)
					}
					if err != nil {
						t.Error(err)
					}
				}
				time.Sleep(14 * time.Millisecond)
			})
			go func() {
				time.Sleep(62 * time.Millisecond)
				r.mu.Lock()
				r.closed = true
				r.notifyLocked()
				r.mu.Unlock()
			}()
			runScheduledWorkers(t, ws, 200*time.Millisecond)
			if calls != 1 || src.gateway.moves.active.Load() || src.gateway.route(7) != nil || dst.schedule.offset != 0 || dst.TakeHandoffStats().PriorityWaits != 0 {
				t.Fatal("abandoned login affected scheduling", calls, dst.schedule.offset)
			}
		})
	}
}
