package golem

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func sendTestTeleport(t testing.TB, src, dst *Worker, id int64, done func()) {
	t.Helper()
	if err := src.CreateEntity(person(id, float64(src.id*100))); err != nil {
		t.Error(err)
		return
	}
	target := TeleportTarget{Position: p.Vec3{X: float32(dst.id * 100)}}
	if err := src.TeleportOnTick(id, target, func(w *Worker, e Entity, err error) {
		if err != nil || w != dst || e == nil || e.EntityID() != id {
			t.Errorf("teleport %d on %d: %v", id, w.id, err)
			return
		}
		done()
	}); err != nil {
		t.Error(err)
	}
}

func TestPriorityManySources(t *testing.T) {
	for _, busy := range []time.Duration{8 * time.Millisecond, 21 * time.Millisecond} {
		t.Run(busy.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ws := scheduledWorkers(t, 8)
				dst := ws[7]
				dst.OnTick(func(float64, *Worker) { time.Sleep(busy) })
				if err := dst.CreateEntity(person(1, 700)); err != nil {
					t.Fatal(err)
				}
				var landed [7]int
				var logins int
				var latest, longestTeleport time.Duration
				// Exercise logins both with and without teleports from the same
				// source that might have just opened its execution slot.
				senders := 7
				if busy == 21*time.Millisecond {
					senders = 6
				}
				for i, src := range ws[:7] {
					src.OnTick(func(float64, *Worker) {
						id := int64(src.Tick()*10) + int64(i)
						if i < senders {
							sent := time.Now()
							sendTestTeleport(t, src, dst, id, func() {
								landed[i]++
								longestTeleport = max(longestTeleport, time.Since(sent))
							})
						}
						if i == 6 && src.Tick()%20 == 5 {
							start := time.Now()
							move := func(w *Worker, _ *Session, err error) {
								if w != dst || err != nil {
									t.Error("login failed", err)
									return
								}
								logins++
								latest = max(latest, time.Since(start))
							}
							bindTestRoute(src, id)
							bindTestRoute(src, id+1)
							if err := src.MoveSession(id, dst.id, move); err != nil {
								t.Error(err)
							}
							if err := src.MoveSessionToEntity(id+1, 1, move); err != nil {
								t.Error(err)
							}
						}
						time.Sleep(21 * time.Millisecond)
					})
				}
				runScheduledWorkers(t, ws, 4*time.Second)
				t.Logf("landed %v, login callbacks %d, longest login %v, pending %d", landed, logins, latest, dst.Stats().Pending)
				for i, n := range landed[:senders] {
					if int(ws[i].Tick())-n > 30 {
						t.Errorf("source %d fell behind during sustained traffic", i)
					}
				}
				if longestTeleport > 600*time.Millisecond {
					t.Errorf("a teleport waited %v during steady traffic", longestTeleport)
				}
				if logins < 16 || latest > 600*time.Millisecond {
					t.Error("login starved behind teleports")
				}
				checkTransferSlots(t, ws)
			})
		})
	}
}

func TestPriorityManyDestinations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 8)
		src := ws[0]
		var pending [7]atomic.Bool
		var landed [7]int
		var longest [7]time.Duration
		for _, dst := range ws[1:] {
			dst.OnTick(func(float64, *Worker) { time.Sleep(8 * time.Millisecond) })
		}
		src.OnTick(func(float64, *Worker) {
			for i, dst := range ws[1:] {
				if pending[i].Swap(true) {
					continue
				}
				start := time.Now()
				sendTestTeleport(t, src, dst, int64(src.Tick()*10)+int64(i), func() {
					landed[i]++
					longest[i] = max(longest[i], time.Since(start))
					pending[i].Store(false)
				})
			}
			time.Sleep(40 * time.Millisecond)
		})
		runScheduledWorkers(t, ws, 8*time.Second)
		t.Logf("landed %v, longest %v", landed, longest)
		for i, n := range landed {
			if n < 10 || longest[i] > time.Second {
				t.Errorf("destination %d starved", i+1)
			}
		}
		checkTransferSlots(t, ws)
	})
}

func TestPrioritySlowTeleportStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		var landed, logins int
		var latest time.Duration
		src.OnTick(func(float64, *Worker) {
			id := int64(src.Tick())
			sendTestTeleport(t, src, dst, id, func() { landed++; time.Sleep(1200 * time.Microsecond) })
			if id%20 == 5 {
				bindTestRoute(src, id)
				start := time.Now()
				if err := src.MoveSession(id, dst.id, func(w *Worker, s *Session, err error) {
					if w != dst || err != nil || s.ID != id {
						t.Error("wrong login", err)
						return
					}
					latest = max(latest, time.Since(start))
					logins++
				}); err != nil {
					t.Error(err)
				}
			}
			time.Sleep(21 * time.Millisecond)
		})
		dst.OnTick(func(float64, *Worker) { time.Sleep(21 * time.Millisecond) })
		runScheduledWorkers(t, ws, 4*time.Second)
		t.Logf("landed %d of %d, logins %d, longest login %v", landed, src.Tick(), logins, latest)
		if int(src.Tick())-landed > 10 || logins < 8 || latest > 300*time.Millisecond {
			t.Error("callbacks starved later requests")
		}
		checkTransferSlots(t, ws)
	})
}

func TestPrioritySlowTeleportBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		var landed int
		var arrivalTick uint64
		src.OnTick(func(float64, *Worker) {
			if src.Tick() == 2 {
				for id := int64(1); id <= 40; id++ {
					sendTestTeleport(t, src, dst, id, func() {
						if landed == 0 {
							arrivalTick = dst.Tick()
						}
						if arrivalTick != dst.Tick() {
							t.Errorf("completion %d slipped to tick %d", id, dst.Tick())
						}
						landed++
						time.Sleep(1200 * time.Microsecond)
					})
				}
			}
			time.Sleep(21 * time.Millisecond)
		})
		runScheduledWorkers(t, ws, 400*time.Millisecond)
		if landed != 40 || dst.TakeHandoffStats().PriorityWaits != 1 || src.TakeHandoffStats().MaxSlotWait > time.Millisecond {
			t.Errorf("expected 40 completions in one turn without holding the source, got %d", landed)
		}
		checkTransferSlots(t, ws)
	})
}

func TestPriorityConcurrentPhases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		var results []<-chan error
		var teleports, sessions int
		src.OnTick(func(float64, *Worker) {
			id := int64(src.Tick() * 2)
			if err := src.CreateEntity(person(id, 0)); err != nil {
				t.Error(err)
				return
			}
			results = append(results, src.Teleport(id, TeleportTarget{Position: p.Vec3{X: 100}}))
			sendTestTeleport(t, src, dst, id+1, func() { teleports++; time.Sleep(1200 * time.Microsecond) })
			bindTestRoute(src, id)
			if err := src.MoveSession(id, dst.id, func(w *Worker, s *Session, err error) {
				if err != nil || w != dst || s.ID != id {
					t.Error("wrong session", err)
					return
				}
				sessions++
			}); err != nil {
				t.Error(err)
			}
			time.Sleep(21 * time.Millisecond)
		})
		dst.OnTick(func(float64, *Worker) { time.Sleep(21 * time.Millisecond) })
		runScheduledWorkers(t, ws, 3*time.Second)
		ordinary := 0
		for _, result := range results {
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
				ordinary++
			default:
			}
		}
		if min(ordinary, teleports, sessions) < len(results)-12 {
			t.Errorf("of %d per phase, ordinary %d, on-tick %d, sessions %d", len(results), ordinary, teleports, sessions)
		}
		checkTransferSlots(t, ws)
	})
}

func TestPriorityAbandonedChoices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 4)
		src, first, canceled, next := ws[0], ws[1], ws[2], ws[3]
		if first.reserveTransferTurn(src) == nil || canceled.reserveTransferTurn(src) != nil || next.reserveTransferTurn(src) != nil {
			t.Fatal("expected a single turn")
		}
		first.finishTransferTurn()
		if next.reserveTransferTurn(src) != nil {
			t.Fatal("skipped the next destination")
		}
		time.Sleep(40 * time.Millisecond)
		if next.reserveTransferTurn(src) == nil {
			t.Fatal("abandoned destination blocked the source")
		}
		next.finishTransferTurn()
		checkTransferSlots(t, ws)
	})
}

func TestPriorityCanceledTeleportYieldsToLogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 4)
		first, canceled, login, dst := ws[0], ws[1], ws[2], ws[3]
		dst.schedule.stop = t.Context().Done()
		sendTestTeleport(t, first, dst, 1, func() {})
		sendTestTeleport(t, canceled, dst, 3, func() {})
		r := bindTestRoute(login, 2)
		if err := login.MoveSession(2, dst.id, func(*Worker, *Session, error) {}); err != nil {
			t.Fatal(err)
		}
		for _, w := range ws[:3] {
			w.gate.Lock()
		}
		driveWorker(t, dst)
		for _, w := range ws[:3] {
			w.progress.record(1)
		}
		driveWorker(t, dst)
		driveWorker(t, dst)
		// The second teleport has next tick's preference. Its removal
		// must leave the following turn available to the login.
		canceled.DeleteEntity(3)
		driveWorker(t, dst)
		driveWorker(t, dst)
		if stats := dst.TakeHandoffStats(); stats.PriorityWaits != 2 || dst.schedule.timeouts[login.id].progress == 0 {
			t.Fatal("canceled booking blocked a login", stats)
		}
		for _, w := range ws[:3] {
			w.gate.Unlock()
		}
		if r.owner != login {
			t.Error("moved through a held slot")
		}
		checkTransferSlots(t, ws)
	})
}

func TestPriorityBatchLifetime(t *testing.T) {
	ws := scheduledWorkers(t, 2)
	src, dst := ws[0], ws[1]
	var calls int
	sendTestTeleport(t, src, dst, 1, func() {
		if _, ok := dst.Get(2); !ok {
			t.Fatal("second transfer did not land in batch")
		}
		if !src.gate.TryLock() {
			t.Fatal("completion still holds the source")
		}
		src.gate.Unlock()
		dst.DeleteEntity(2)
		if err := dst.CreateEntity(person(2, 100)); err != nil {
			t.Fatal(err)
		}
		calls++
	})
	if err := src.CreateEntity(person(2, 0)); err != nil {
		t.Fatal(err)
	}
	if err := src.TeleportOnTick(2, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, e Entity, err error) {
		if calls != 1 || w != dst || e != nil || !errors.Is(err, ErrAuthority) {
			t.Fatal("stale callback", w.id, e, err)
		}
		calls++
	}); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, dst)
	driveWorker(t, src)
	if calls != 2 || src.teleportCount != 0 || len(src.outgoing) != 0 {
		t.Fatal("leaked or repeated completion", calls)
	}
}

func TestPriorityRecurringLongTicks(t *testing.T) {
	for _, ms := range []int{60, 100, 300} {
		t.Run(fmt.Sprint(ms), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ws := scheduledWorkers(t, 2)
				src, dst := ws[0], ws[1]
				var landed int
				src.OnTick(func(float64, *Worker) {
					sendTestTeleport(t, src, dst, int64(src.Tick()), func() { landed++ })
					time.Sleep(time.Duration(ms) * time.Millisecond)
				})
				dst.OnTick(func(float64, *Worker) { time.Sleep(8 * time.Millisecond) })
				runScheduledWorkers(t, ws, 8*time.Second)
				stats := dst.TakeHandoffStats()
				t.Logf("arrivals %d of %d, timeouts %d of %d, destination %.2f Hz", landed, src.Tick(), stats.PriorityMisses, stats.PriorityWaits, float64(dst.Tick())/8)
				if int(src.Tick())-landed > 4 || stats.PriorityMisses > 2 {
					t.Error("repeated full waits on predictable long ticks")
				}
				checkTransferSlots(t, ws)
			})
		})
	}
}
