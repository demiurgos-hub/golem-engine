package golem

import (
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// BenchmarkLocalAuthority compares the same local registry and Server lookups
// with actual player dispatch. The entity and session stay on one Worker.
func BenchmarkLocalAuthority(b *testing.B) {
	w := scheduledWorkers(b, 2)[0]
	bindTestRoute(w, 1)
	if err := w.CreateEntity(person(1, 0), 1); err != nil {
		b.Fatal(err)
	}
	w.SetPlayerCommandRouter(func(int64, Entity, any) error { return nil }, nil)
	for _, tc := range []struct {
		name string
		f    func()
	}{
		{"registry", func() { w.reg.Get(1) }},
		{"get", func() { w.Get(1) }},
		{"owned-registry", func() { w.reg.OwnedEntity(1, 1) }},
		{"owned", func() { w.OwnedEntity(1, 1) }},
		{"command", func() {
			if err := w.RoutePlayerCommand(1, 1, 1, PlayerCommandStream); err != nil {
				b.Fatal(err)
			}
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				tc.f()
			}
		})
	}
}

// BenchmarkMigrationCosts advances fixed simulation steps without a wall
// clock wait. These measurements isolate work and do not measure cadence.
func BenchmarkMigrationCosts(b *testing.B) {
	for _, mode := range []string{"moving", "stationary", "reversal", "mixed"} {
		b.Run(mode, func(b *testing.B) {
			ws := scheduledWorkers(b, 3)
			a, z := ws[0], ws[1]
			frames := make([]time.Duration, 0, b.N)
			var transit, installation, callbacks []time.Duration
			for _, w := range ws {
				w.observeMigration = func(m *migration, d, cost time.Duration) {
					transit = append(transit, d)
					installation = append(installation, cost)
					callbacks = append(callbacks, m.callbacks)
				}
			}
			e := person(1, 0)
			var completed, refreshes, lost, rounds int
			if mode == "mixed" {
				for i := range 160 {
					id := int64(1 + i)
					src := ws[i%2]
					if err := src.CreateEntity(person(id, float64(src.id)*100)); err != nil {
						b.Fatal(err)
					}
					bindTestRoute(src, id)
				}
			} else {
				if err := a.CreateEntity(e); err != nil {
					b.Fatal(err)
				}
				if mode == "reversal" {
					d := collision3d.NewSimpleBackend()
					a.SetCollision3DBackend(d)
					z.SetCollision3DBackend(collision3d.NewSimpleBackend())

				} else {
					bindTestRoute(a, 7)
					if err := a.BindAvatar(7, 1, AvatarOptions{FOIRadius: 4}); err != nil {
						b.Fatal(err)
					}
					a.OnTransferReturn(func(Entity, WorkerID, error) {
						if _, ok := a.restoreKnown[7]; ok {
							refreshes++
						}
					})
					z.AdmitTransfer(func(int64, Point) error { return ErrWorkerBusy })
					e.SetPosition(100, 0)
				}
			}
			step := func(w *Worker) {
				if err := w.step(.02, 20*time.Millisecond); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				start := time.Now()
				switch mode {
				case "mixed":
					dst := ws[2]
					for j := range 160 {
						id := int64(1 + j)
						from, to := ws[j%2], dst
						if i%2 != 0 {
							from, to = to, from
						}
						if err := from.MoveSession(id, to.id, func(_ *Worker, _ *Session, err error) {
							if err != nil {
								b.Fatal(err)
							}
							completed++
						}); err != nil {
							b.Fatal(err)
						}
						if err := from.TeleportOnTick(id, TeleportTarget{Position: p.Vec3{X: float32(to.id) * 100}}, func(_ *Worker, _ Entity, err error) {
							if err != nil {
								b.Fatal(err)
							}
							completed++
						}); err != nil {
							b.Fatal(err)
						}
					}
					for pass := 0; ; pass++ {
						if pass > 12 {
							b.Fatal("queue did not drain")
						}
						rounds++
						for _, w := range ws {
							w.publishSessions()
							w.publishDepartures()
						}
						for _, w := range ws {
							w.drainArrivals(20 * time.Millisecond)
						}
						for _, w := range ws {
							w.settleEntities(false)
							w.settleSessions(false)
						}
						if completed == (i+1)*320 {
							break
						}
					}
				case "reversal":
					// Reset the registration on every iteration, even if a buggy
					// baseline removed the previous one during delayed settlement.
					a.detector().Add(1, collision3d.Sphere{R: .5}, 1, 1, false)
					for j := range 2 {
						src, dst := ws[j], ws[1-j]
						result := src.Teleport(1, TeleportTarget{Position: p.Vec3{X: float32(dst.id) * 100}})
						src.publishDepartures()
						dst.drainArrivals(time.Second)
						if err := <-result; err != nil {
							b.Fatal(err)
						}
						completed++
					}
					a.settleEntities(false)
					z.settleEntities(false)
					if _, _, _, _, ok := a.detector().(workerDetector).ShapeFor(1); !ok {
						lost++
					}
				default:
					if mode == "moving" {
						e.SetPosition(100+float32(i%50)*.1, 0)
					}
					step(a)
					step(z)
				}
				frames = append(frames, time.Since(start))
			}
			b.StopTimer()
			a.settleEntities(false)
			var refused, pending int
			for _, w := range ws {
				pending += w.Stats().Pending
				refused += int(w.Stats().Refused)
			}
			b.ReportMetric(float64(pending), "pending")
			b.ReportMetric(float64(refused), "refused")
			b.ReportMetric(float64(rounds), "rounds")
			b.ReportMetric(float64(refreshes), "refreshes")
			b.ReportMetric(float64(completed), "completed")
			b.ReportMetric(float64(lost), "lost")
			reportDurations(b, "work", frames)
			reportDurations(b, "transit", transit)
			reportDurations(b, "install", installation)
			reportDurations(b, "callbacks", callbacks)
		})
	}
}
