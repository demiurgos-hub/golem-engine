package golem

import (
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

func TestMigrationManySources(t *testing.T) {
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
				// source publishing both kinds of work on the same tick.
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

			})
		})
	}
}

func TestMigrationManyDestinations(t *testing.T) {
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

	})
}

func TestMigrationSlowTeleportStream(t *testing.T) {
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

	})
}

func TestMigrationSlowTeleportBurst(t *testing.T) {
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
						if arrivalTick+uint64(landed/5) != dst.Tick() {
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
		if landed != 40 {
			t.Errorf("expected 40 completions in eight ticks, got %d", landed)
		}

	})
}

func TestMigrationConcurrentPhases(t *testing.T) {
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

	})
}

func TestMigrationRecurringLongTicks(t *testing.T) {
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
				if int(src.Tick())-landed > 4 || dst.Tick() < 390 {
					t.Error("progress lost with slow source")
				}

			})
		})
	}
}
