package golem

import (
	"context"
	"testing"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// BenchmarkWorkerHandoffPressure submits one teleport and two session moves
// every other source tick. Use -benchtime=150x or more for tail measurements.
// Each loop has fixed synthetic work. Report the other tick work separately.
func BenchmarkWorkerHandoffPressure(b *testing.B) {
	for _, tc := range []struct {
		name                string
		source, destination time.Duration
	}{
		{"light", 2 * time.Millisecond, 2 * time.Millisecond},
		{"overlap", 8 * time.Millisecond, 8 * time.Millisecond},
		{"near-full", 8 * time.Millisecond, 19800 * time.Microsecond},
		{"source-over", 21 * time.Millisecond, 8 * time.Millisecond},
		{"destination-over", 8 * time.Millisecond, 40 * time.Millisecond},
		{"both-over", 21 * time.Millisecond, 21 * time.Millisecond},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ws := scheduledWorkers(b, 8)
			src, dst := ws[6], ws[1]
			if err := dst.CreateEntity(person(1, 100)); err != nil {
				b.Fatal(err)
			}
			ctx, cancel := context.WithCancel(b.Context())
			defer cancel()
			var latency [3][]time.Duration
			var wall, overhead, install, transit, callbacks, engine []time.Duration
			var callbackTime time.Duration
			dst.observeMigration = func(m *migration, travel, cost time.Duration) {
				transit = append(transit, travel)
				install = append(install, cost)
				callbacks = append(callbacks, m.callbacks)
				callbackTime += m.callbacks
			}

			var first, last time.Time
			var work time.Duration
			var peak, overruns, completed int
			submitted, finished := make(chan struct{}), make(chan struct{}, 1)
			src.OnTick(func(float64, *Worker) {
				start := time.Now()
				if tick := int(src.Tick()); tick >= 4 && tick%2 == 0 && tick <= 2*b.N+2 {
					id := int64(tick)
					if err := src.CreateEntity(person(id, 600)); err != nil {
						b.Error(err)
						cancel()
						return
					}
					bindTestRoute(src, id)
					bindTestRoute(src, id+1)
					sent := time.Now()
					receive := func(kind int, w *Worker, err error) {
						if err != nil || w != dst {
							b.Errorf("unexpected completion on %d: %v", w.ID(), err)
							cancel()
							return
						}
						latency[kind] = append(latency[kind], time.Since(sent))
						completed++
					}
					if err := src.TeleportOnTick(id, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, _ Entity, err error) { receive(0, w, err) }); err != nil {
						b.Error(err)
						cancel()
						return
					}
					if err := src.MoveSession(id, dst.ID(), func(w *Worker, _ *Session, err error) { receive(1, w, err) }); err != nil {
						b.Error(err)
						cancel()
						return
					}
					if err := src.MoveSessionToEntity(id+1, 1, func(w *Worker, _ *Session, err error) { receive(2, w, err) }); err != nil {
						b.Error(err)
						cancel()
						return
					}
					if tick == 2*b.N+2 {
						close(submitted)
					}
				}
				runBenchmarkWork(start, tc.source)
			})
			dst.OnTick(func(float64, *Worker) {
				start := time.Now()
				runBenchmarkWork(start, tc.destination)
				work = time.Since(start)
			})
			dst.OnTickEnd(func(tick uint64, elapsed time.Duration) {
				dst.TakeHandoffStats()
				if tick > 1 {
					last = time.Now()
					if first.IsZero() {
						first = last
					}
					wall = append(wall, elapsed)
					overhead = append(overhead, elapsed-work)
					engine = append(engine, elapsed-work-callbackTime)
					peak = max(peak, dst.Stats().Pending)
					if elapsed > 20*time.Millisecond {
						overruns++
					}
				}
				callbackTime = 0
				if completed == 3*b.N {
					select {
					case finished <- struct{}{}:
					default:
					}
				}
			})
			done := make(chan error, 1)
			b.ResetTimer()
			go func() { done <- src.gateway.root.Run(ctx) }()
			select {
			case <-submitted:
				select {
				case <-finished:
				case <-time.After(2 * time.Second):
				case <-ctx.Done():
				}
			case err := <-done:
				b.Fatal(err)
			case <-ctx.Done():
			}
			cancel()
			if err := <-done; err != nil && err != context.Canceled {
				b.Fatal(err)
			}
			b.StopTimer()
			missing := 3 * b.N
			for i, kind := range []string{"teleport", "move", "login"} {
				reportDurations(b, kind, latency[i])
				missing -= len(latency[i])
			}
			reportDurations(b, "transit", transit)
			reportDurations(b, "install", install)
			reportDurations(b, "dst-tick", wall)
			reportDurations(b, "dst-extra", overhead)
			reportDurations(b, "callbacks", callbacks)
			reportDurations(b, "dst-engine", engine)
			b.ReportMetric(float64(missing), "unresolved")
			if missing != 0 {
				b.Errorf("%d missing completions", missing)
			}
			b.ReportMetric(float64(peak), "peak-pending")
			b.ReportMetric(float64(overruns), "dst-overruns")
			b.ReportMetric(float64(len(wall)), "dst-ticks")
			if last.After(first) {
				b.ReportMetric(float64(len(wall)-1)/last.Sub(first).Seconds(), "dst-Hz")
			}
		})
	}
}

// Sleep for most of the synthetic load, then finish at the intended time
// without rounding every near-full tick up to the next timer wake.
func runBenchmarkWork(start time.Time, work time.Duration) {
	time.Sleep(work - time.Since(start) - time.Millisecond)
	for time.Since(start) < work {
	}
}
