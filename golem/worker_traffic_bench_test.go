package golem

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// BenchmarkMeshTraffic measures complete wall-clock bursts. Use -benchtime=1x.
// The same driver runs on the previous scheduler without the optional probe.
func BenchmarkMeshTraffic(b *testing.B) {
	for _, tc := range []struct {
		sites          int
		pattern        string
		work           time.Duration
		waves          int
		rate, callback time.Duration
	}{
		{8, "all", 21 * time.Millisecond, 100, 100 * time.Millisecond, 0},
		{2, "login", 21 * time.Millisecond, 1, 0, 1200 * time.Microsecond},
		{2, "login", 21 * time.Millisecond, 1, 0, 300 * time.Microsecond},
		{2, "crossing", 8 * time.Millisecond, 80, 0, 0},
		{2, "channel", 8 * time.Millisecond, 80, 0, 0},
		{1, "single", 8 * time.Millisecond, 60, 0, 0},
		{2, "pair", 19400 * time.Microsecond, 60, 0, 0},
		{8, "in", 8 * time.Millisecond, 60, 0, 0},
		{8, "out", 40 * time.Millisecond, 30, 0, 0},
		{4, "all", 300 * time.Millisecond, 5, 0, 0},
		{16, "all", 8 * time.Millisecond, 40, 0, 0},
	} {
		b.Run(fmt.Sprintf("%s-%d-%s-%s", tc.pattern, tc.sites, tc.work, tc.callback), func(b *testing.B) {
			for range b.N {
				ws := scheduledWorkers(b, tc.sites)
				type measurements struct {
					latency, work, transit, install, callbacks, engine []time.Duration
					first, last                                        time.Time
					over, peak, refused                                int
					done                                               time.Duration
				}
				data := make([]measurements, len(ws))
				var want int
				var completed atomic.Int64
				ready := make(chan struct{}, 1)
				ctx, cancel := context.WithCancel(b.Context())
				var start time.Time
				var channelResults []<-chan error
				starts := make([]time.Time, tc.waves+1)
				for i, w := range ws {
					d := &data[i]
					var peers []*Worker
					for j, other := range ws {
						if i == j && tc.pattern != "single" {
							continue
						}
						if tc.pattern == "in" && j != 0 || tc.pattern != "all" && tc.pattern != "in" && i != 0 {
							continue
						}
						if tc.pattern == "login" {
							for range 100 {
								peers = append(peers, other)
							}
						} else {
							peers = append(peers, other)
						}
					}
					want += tc.waves * len(peers)
					var spent time.Duration
					wave := 0
					var callbackTime time.Duration
					w.observeMigration = func(m *migration, transit, install time.Duration) {
						d.transit = append(d.transit, transit)
						d.install = append(d.install, install)
						d.callbacks = append(d.callbacks, m.callbacks)
						callbackTime += m.callbacks
					}
					if tc.pattern == "crossing" || tc.pattern == "channel" {
						w.OnArrival(func(e Entity, from WorkerID) {
							if w.id != 1 || from != 0 {
								b.Error("wrong crossing")
								return
							}
							d.latency = append(d.latency, time.Since(starts[e.EntityID()/100000]))
							d.done = max(d.done, time.Since(start))
							w.DeleteEntity(e.EntityID())
							if completed.Add(1) == int64(want) {
								ready <- struct{}{}
							}
						})
					}
					w.OnTick(func(_ float64, _ *Worker) {
						if wave < tc.waves && !time.Now().Before(start.Add(time.Duration(wave)*tc.rate)) {
							wave++
							for k, dst := range peers {
								id := int64(wave*100000 + i*1000 + k + 1)
								sent := time.Now()
								finish := func(target *Worker, err error) {
									if err != nil || target != dst {
										b.Error(target.ID(), err)
										return
									}
									out := &data[int(target.id)]
									out.latency = append(out.latency, time.Since(sent))
									if tc.callback > 0 {
										runBenchmarkWork(time.Now(), tc.callback)
									}
									out.done = max(out.done, time.Since(start))
									if completed.Add(1) == int64(want) {
										ready <- struct{}{}
									}
								}
								var err error
								if tc.pattern == "crossing" || tc.pattern == "channel" {
									starts[wave] = sent
									e := person(id, 0)
									if err = w.CreateEntity(e); err != nil {
										b.Error(err)
										return
									}
									if tc.pattern == "crossing" {
										e.SetPosition(100, 0)
									} else {
										channelResults = append(channelResults, w.Teleport(id, TeleportTarget{Position: p.Vec3{X: 100}}))
									}
								} else if tc.pattern == "login" {
									bindTestRoute(w, id)
									err = w.MoveSession(id, dst.id, func(target *Worker, _ *Session, err error) { finish(target, err) })
								} else {
									if err = w.CreateEntity(person(id, float64(w.id)*100)); err != nil {
										b.Error(err)
										return
									}
									err = w.TeleportOnTick(id, TeleportTarget{Position: p.Vec3{X: float32(dst.id * 100)}}, func(target *Worker, e Entity, err error) {
										finish(target, err)
										if e != nil {
											target.DeleteEntity(id)
										}
									})
								}
								if err != nil {
									d.refused++
								}
							}
						}
						work := tc.work
						if work == 21*time.Millisecond && tc.pattern == "all" {
							work += time.Duration(i%3) * time.Millisecond
						}
						began := time.Now()
						time.Sleep(work)
						spent = time.Since(began)
					})
					w.OnTickEnd(func(_ uint64, elapsed time.Duration) {
						if time.Now().Before(start) {
							return
						}
						if d.first.IsZero() {
							d.first = time.Now()
						}
						d.last = time.Now()
						d.work = append(d.work, elapsed-spent)
						d.engine = append(d.engine, elapsed-spent-callbackTime)
						callbackTime = 0
						if elapsed > 20*time.Millisecond {
							d.over++
						}
						d.peak = max(d.peak, w.Stats().Pending)
					})
				}
				b.ResetTimer()
				start = time.Now().Add(60 * time.Millisecond)
				results := make(chan error, len(ws))
				for _, w := range ws {
					go func() { results <- w.run(ctx) }()
				}
				select {
				case <-ready:
				case <-time.After(22 * time.Second):
				}
				time.Sleep(2*max(tc.work, 20*time.Millisecond) + 30*time.Millisecond)
				cancel()
				for range ws {
					if err := <-results; err != context.Canceled {
						b.Error(err)
					}
				}
				b.StopTimer()
				for _, ch := range channelResults {
					select {
					case err := <-ch:
						if err != nil {
							b.Error(err)
						}
					default:
						b.Error("missing channel result")
					}
				}
				var latency, work, transit, install, callbacks, engine []time.Duration
				var done, elapsed time.Duration
				var ticks, over, refused, peak, pending int
				for i, d := range data {
					latency = append(latency, d.latency...)
					transit = append(transit, d.transit...)
					install = append(install, d.install...)
					refused += d.refused
					pending += ws[i].Stats().Pending
					peak = max(peak, d.peak)
					done = max(done, d.done)
					if tc.pattern == "login" && i == 0 {
						continue
					}
					work = append(work, d.work...)
					callbacks = append(callbacks, d.callbacks...)
					engine = append(engine, d.engine...)
					over += d.over
					ticks += len(d.work) - 1
					elapsed += d.last.Sub(d.first)
				}
				for key, vals := range map[string][]time.Duration{"callbacks": callbacks, "engine": engine, "extra": work, "latency": latency, "transit": transit, "install": install} {
					reportDurations(b, key, vals)
					if len(vals) > 0 {
						b.ReportMetric(float64(slices.Max(vals))/1e6, key+"-max-ms")
					}
				}
				b.ReportMetric(float64(done)/1e6, "drain-ms")
				b.ReportMetric(float64(ticks)/elapsed.Seconds(), "Hz")
				b.ReportMetric(float64(len(latency)), "completed")
				b.ReportMetric(float64(over), "overruns")
				b.ReportMetric(float64(len(work)), "ticks")
				b.ReportMetric(float64(peak), "peak")
				b.ReportMetric(float64(refused), "refused")
				b.ReportMetric(float64(want-len(latency)), "unresolved")
				b.ReportMetric(float64(pending), "pending")
				if len(latency) != want || refused != 0 || pending != 0 {
					b.Errorf("received %d of %d, refused %d pending %d", len(latency), want, refused, pending)
				}
			}
		})
	}
}
