package golem

import (
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestMigrationTransferUnderLoad(t *testing.T) {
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
				t.Logf("last callback %v, longest tick %v", latest, maxWall)
				if calls != [3]int{1, 1, 1} || dst.Stats().Pending != 0 || src.gateway.moving.Load() != 0 || src.teleportCount != 0 || dst.AuthorityGeneration(1) == 0 {
					t.Fatalf("calls=%v pending=%d stats=%+v", calls, dst.Stats().Pending, stats)
				}
				if maxWall != tc.destination || dst.TakeHandoffStats() != (HandoffStats{}) {
					t.Errorf("incorrect wait accounting, max tick %v: %+v", maxWall, stats)
				}
				if tc.source <= 21*time.Millisecond && latest > 180*time.Millisecond {
					t.Errorf("late completion %v", latest)
				}
				if ws[0].Tick() < 99 {
					t.Error("unrelated worker lost cadence")
				}

			})
		})
	}
}

func TestMigrationOrdinaryTransfers(t *testing.T) {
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
		if dst.Stats().Pending != 0 || src.Stats().Transfers != 2 {
			t.Fatal(src.Stats(), dst.Stats())
		}

	})
}

func TestMigrationTransferCycle(t *testing.T) {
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
			if w.Tick() < 60 || w.Stats().Pending != 0 {
				t.Errorf("Worker %d tick %d, stats %+v", w.ID(), w.Tick(), w.Stats())
			}
		}

	})
}

func TestMigrationBeyondWaitLimit(t *testing.T) {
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
					if w.localSessions[int64(2-i)] == nil {
						t.Errorf("Worker %d missed a move or exceeded its wait limit", i)
					}
				}

			})
		})
	}
}

func TestMigrationSlowCompletionReleasesSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		bindTestRoute(src, 7)
		calls := 0
		src.OnTick(func(float64, *Worker) {
			if src.Tick() == 2 {
				err := src.MoveSession(7, 1, func(w *Worker, _ *Session, err error) {
					if w != dst || err != nil {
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
		if calls != 1 {
			t.Error("source yield exceeded grace period", calls)
		}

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
			if calls != 1 || src.gateway.moving.Load() != 0 || src.gateway.route(7) != nil {
				t.Fatal("abandoned login affected scheduling", calls)
			}
		})
	}
}
