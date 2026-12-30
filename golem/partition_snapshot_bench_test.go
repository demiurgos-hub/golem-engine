package golem

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// BenchmarkPartitionSnapshot runs real Worker loops and durable saves with a
// fixed total population, 160 edits per tick, and one concurrent group move
// per save on multi-site layouts. Allocations cover the live server as well.
func BenchmarkPartitionSnapshot(b *testing.B) {
	for _, n := range []int{1, 2, 4, 8} {
		for _, reuse := range []bool{false, true} {
			b.Run(fmt.Sprintf("workers=%d/reuse=%t", n, reuse), func(b *testing.B) { benchmarkPartitionSnapshot(b, n, reuse, "plain") })
		}
	}
}

// BenchmarkMeshSaveOnly isolates durable capture from the end-to-end
// latency of submitting a group move at the same time as every save.
func BenchmarkMeshSaveOnly(b *testing.B) {
	for _, n := range []int{1, 2, 4, 8} {
		for _, reuse := range []bool{false, true} {
			b.Run(fmt.Sprintf("workers=%d/reuse=%t", n, reuse), func(b *testing.B) { benchmarkPartitionSnapshot(b, n, reuse, "save-only") })
		}
	}
}

// BenchmarkSnapshotGame compares empty game hooks, one tick of deferred
// preparation with a 4 KiB copy per Worker, and ongoing acknowledged trades
// with that same payload embedded under each game-owned inventory key.
func BenchmarkSnapshotGame(b *testing.B) {
	for _, mode := range []string{"empty", "prepare", "exchange"} {
		for _, n := range []int{1, 2, 4, 8} {
			for _, reuse := range []bool{false, true} {
				b.Run(fmt.Sprintf("%s/workers=%d/reuse=%t", mode, n, reuse), func(b *testing.B) { benchmarkPartitionSnapshot(b, n, reuse, mode) })
			}
		}
	}
}

func reportDurations(b *testing.B, name string, values []time.Duration) {
	if len(values) == 0 {
		return
	}
	slices.Sort(values)
	b.ReportMetric(float64(values[len(values)-1])/1e6, name+"-max-ms")
	b.ReportMetric(float64(values[(len(values)-1)/2]+values[len(values)/2])/2e6, name+"-median-ms")
	b.ReportMetric(float64(values[(len(values)*99+99)/100-1])/1e6, name+"-p99-ms")
}

func benchmarkPartitionSnapshot(b *testing.B, n int, reuse bool, mode string) {
	const population = 16384
	const hz = 50
	cfg := PartitionConfig{Bounds: Bounds{Point{-50, -50}, Point{float64(n * 100), 50}}, WorkerFOI: 5}
	for i := range n {
		cfg.Sites = append(cfg.Sites, Point{X: float64(i * 100)})
	}
	s, err := NewPartitionedServer(ServerConfig{CellSize: 4, TickRate: hz, ReuseSnapshotRecords: reuse}, cfg)
	if err != nil {
		b.Fatal(err)
	}
	ws := s.Workers()
	type sample struct {
		ticks, captures, withCapture, prepares []time.Duration
		captured                               bool
		warm                                   bool
		first, last                            time.Time
	}
	samples := make([]sample, n)
	var measuring atomic.Bool
	game := newExchangeGame(n)
	staged := make([][]byte, n)
	var pauses, saves, handoffs []time.Duration
	s.gateway.snapshots.testHookRelease = func(d time.Duration) {
		if measuring.Load() {
			pauses = append(pauses, d)
		}
	}
	for i, w := range ws {
		w.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
		entities := make([]*generatedBenchEntity, population/n)
		for j := range entities {
			e := &generatedBenchEntity{state: generatedBenchState{
				PosX: float32(i*100 + j%80 - 40), PosY: float32((j/80)%80 - 40), Kind: "rock", Health: 100, Armor: 5, Flags: uint32(j % 7), Resources: []uint32{3, 1, 4, 1},
			}}
			if err := w.CreateEntity(e); err != nil {
				b.Fatal(err)
			}
			entities[j] = e
		}
		switch mode {
		case "empty":
			w.OnSnapshotPrepare(func(SnapshotInfo) (bool, error) { return true, nil })
			w.OnSnapshotCapture(func(*SnapshotCapture) error { return nil })
		case "prepare", "exchange":
			var last uint64
			data := make([]byte, 4096)
			key := fmt.Sprintf("inventory-%d", i)
			w.OnSnapshotPrepare(func(info SnapshotInfo) (bool, error) {
				if mode == "exchange" {
					return game.ready(info)
				}
				ready := last == info.ID
				last = info.ID
				return ready, nil
			})
			w.OnSnapshotCapture(func(c *SnapshotCapture) error {
				binary.LittleEndian.PutUint64(data, uint64(game.bags[i]))
				if mode == "exchange" {
					return c.PutBlock(key, data)
				}
				staged[i] = slices.Clone(data)
				return nil
			})
		}
		w.OnTick(func(_ float64, w *Worker) {
			if mode == "exchange" {
				game.step(w)
			}
			for j := range 160 / n {
				entities[(int(w.Tick())*160/n+j)%len(entities)].change()
			}
		})
		w.OnTickEnd(func(_ uint64, wall time.Duration) {
			m := &samples[i]
			if !m.warm || (!measuring.Load() && !m.captured) {
				return
			}
			if m.captured {
				m.withCapture = append(m.withCapture, wall)
				m.captured = false
			}
			m.ticks = append(m.ticks, wall)
			m.last = time.Now()
			if m.first.IsZero() {
				m.first = m.last
			}
		})
	}
	for _, id := range []int64{population + 1, population + 2} {
		if err := ws[0].CreateEntity(person(id, float64(id-population))); err != nil {
			b.Fatal(err)
		}
	}
	if err := ws[0].SetAuthorityGroup(population+1, population+2); err != nil {
		b.Fatal(err)
	}
	s.gateway.snapshots.testHookPhase = func(w *Worker, d time.Duration, captured bool) {
		m := &samples[w.ID()]
		if !m.warm {
			m.warm = captured
			return
		}
		if captured {
			m.captures = append(m.captures, d)
			m.captured = true
		} else {
			m.prepares = append(m.prepares, d)
		}
	}
	ctx, cancel := context.WithCancel(b.Context())
	done := make(chan error, 1)
	path := filepath.Join(b.TempDir(), "world")
	old := writeSnapshotAsync
	var written int64
	var ioTime time.Duration
	writeSnapshotAsync = func(path string, data []byte) <-chan error {
		result := make(chan error, 1)
		start := time.Now()
		saved := old(path, data)
		go func() {
			err := <-saved
			ioTime += time.Since(start)
			written += int64(len(data))
			result <- err
		}()
		return result
	}
	defer func() { writeSnapshotAsync = old }()
	ready := make(chan struct{}, n)
	for _, w := range ws {
		w.OnTickStart(func(tick uint64) {
			if tick == 2 {
				ready <- struct{}{}
			}
		})
	}
	go func() { done <- s.Run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			b.Error(err)
		}
	})
	defer stop()
	for range n {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			b.Fatal("Worker startup timeout")
		}
	}
	if _, err := s.CaptureSnapshotOnTick(ctx, "fp"); err != nil {
		b.Fatal(err)
	}
	var saveTime, handoff time.Duration
	var peakQueue int
	var retries uint64
	measuring.Store(true)
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if mode == "exchange" {
			select {
			case <-game.started:
			case <-time.After(time.Second):
				b.Fatal("no exchanges")
			}
		}
		src, dst := ws[i%n], ws[(i+1)%n]
		var transfer chan (<-chan error)
		if n > 1 && mode != "save-only" {
			transfer = make(chan (<-chan error), 1)
			if err := src.Post(func(*Server) {
				transfer <- src.Teleport(population+1, TeleportTarget{Position: p.Vec3{X: float32(dst.ID() * 100)}})
			}); err != nil {
				b.Fatal(err)
			}
		}
		start := time.Now()
		if err := <-s.SaveSnapshotOnTick("fp", path); err != nil {
			b.Fatal(err)
		}
		saves = append(saves, time.Since(start))
		saveTime += saves[i]
		if n > 1 && mode != "save-only" {
			peakQueue = max(peakQueue, dst.Stats().Pending)
			if err := <-<-transfer; err != nil {
				b.Fatal(err)
			}
			handoffs = append(handoffs, src.Stats().LastHandoff)
			handoff += handoffs[i]
		}
	}
	b.StopTimer()
	measuring.Store(false)
	stop()
	var ticks, captures, withCapture, prepares []time.Duration
	slowest := make([]time.Duration, b.N)
	var elapsed time.Duration
	var periods, overruns int
	for i, w := range ws {
		m := samples[i]
		retries += w.Stats().Retries
		if len(m.captures) != b.N || len(m.withCapture) != b.N {
			b.Fatalf("Worker %d has %d captures and %d capture ticks", i, len(m.captures), len(m.withCapture))
		}
		for j, d := range m.captures {
			slowest[j] = max(slowest[j], d)
		}
		withCapture = append(withCapture, m.withCapture...)
		prepares = append(prepares, m.prepares...)
		ticks = append(ticks, m.ticks...)
		captures = append(captures, m.captures...)
		if len(m.ticks) > 1 {
			elapsed += m.last.Sub(m.first)
			periods += len(m.ticks) - 1
		}
	}
	for _, d := range ticks {
		if d > time.Second/hz {
			overruns++
		}
	}
	if len(captures) != n*b.N || len(ticks) == 0 {
		b.Fatalf("captures=%d, ticks=%d", len(captures), len(ticks))
	}
	if len(pauses) != b.N {
		b.Fatalf("missing suspension samples: %d", len(pauses))
	}
	reportDurations(b, "capture", captures)
	reportDurations(b, "slowest", slowest)
	reportDurations(b, "capture-tick", withCapture)
	reportDurations(b, "prepare", prepares)
	reportDurations(b, "tick", ticks)
	reportDurations(b, "suspension", pauses)
	reportDurations(b, "save", saves)
	reportDurations(b, "handoff", handoffs)
	b.ReportMetric(float64(overruns), "overruns")
	b.ReportMetric(float64(len(ticks)), "ticks")
	if elapsed > 0 {
		b.ReportMetric(float64(periods)/elapsed.Seconds(), "Hz")
	}
	b.ReportMetric(float64(written)/1e6/ioTime.Seconds(), "write-MB/s")
	b.ReportMetric(saveTime.Seconds()*1e3/float64(b.N), "save-ms")
	if n > 1 && mode != "save-only" {
		b.ReportMetric(handoff.Seconds()*1e3/float64(b.N), "handoff-ms")
		b.ReportMetric(float64(peakQueue), "max-pending-at-save")
		b.ReportMetric(float64(retries), "retries")
	}
}

// BenchmarkWorkerContinuations measures admission to tick delivery including
// scheduling and contention, with two offset 50 Hz Workers and an idle peer.
func BenchmarkWorkerContinuations(b *testing.B) {
	for _, kind := range []string{"relocate", "teleport"} {
		b.Run(kind, func(b *testing.B) {
			s, err := NewPartitionedServer(ServerConfig{TickRate: 50, CellSize: 8}, threeRegions())
			if err != nil {
				b.Fatal(err)
			}
			ws := s.Workers()
			type timings struct {
				arrival                                   bool
				ticks, overruns                           int
				first, last                               time.Time
				work, transit, install, callbacks, engine []time.Duration
			}
			observed := make([]timings, len(ws))
			for i, w := range ws {
				d := &observed[i]
				w.observeMigration = func(m *migration, transit, install time.Duration) {
					d.arrival = true
					d.transit = append(d.transit, transit)
					d.install = append(d.install, install)
					d.callbacks = append(d.callbacks, m.callbacks)
				}
				w.OnTickEnd(func(tick uint64, elapsed time.Duration) {
					if tick < 2 {
						return
					}
					if d.ticks == 0 {
						d.first = time.Now()
					}
					d.last = time.Now()
					d.ticks++
					if elapsed > 20*time.Millisecond {
						d.overruns++
					}
					if d.arrival {
						d.work = append(d.work, elapsed)
						d.engine = append(d.engine, elapsed-d.callbacks[len(d.callbacks)-1])
						d.arrival = false
					} else if i == 2 {
						d.work = append(d.work, elapsed)
					}
				})

				w.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
			}
			if kind == "teleport" {
				if err := ws[0].CreateEntity(person(1, -100)); err != nil {
					b.Fatal(err)
				}
			} else {
				bindTestRoute(ws[0], 17)
			}
			ctx, cancel := context.WithCancel(b.Context())
			done := make(chan error, 1)
			ready := make(chan struct{})
			ws[0].OnTickStart(func(t uint64) {
				if t == 2 {
					close(ready)
				}
			})
			go func() { done <- s.Run(ctx) }()
			defer cancel()
			<-ready
			results := make(chan time.Duration, 1)
			samples := make([]time.Duration, 0, b.N)
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				a, dst := ws[i%2], ws[(i+1)%2]
				if err := a.Post(func(*Server) {
					started := time.Now()
					finish := func(w *Worker, err error) {
						if err != nil || w != dst {
							b.Error("completion", err)
						}
						results <- time.Since(started)
					}
					var err error
					if kind == "teleport" {
						err = a.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: float32(int(dst.ID())*100 - 100)}}, func(w *Worker, e Entity, err error) { finish(w, err) })
					} else {
						err = a.MoveSession(17, dst.ID(), func(w *Worker, s *Session, err error) { finish(w, err) })
					}
					if err != nil {
						finish(a, err)
					}
				}); err != nil {
					b.Fatal(err)
				}
				select {
				case d := <-results:
					samples = append(samples, d)
				case <-time.After(2 * time.Second):
					b.Fatal("no completion")
				}
			}
			b.StopTimer()
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				b.Fatal(err)
			}
			reportDurations(b, "latency", samples)
			var all timings
			var elapsed time.Duration
			for _, d := range observed[:2] {
				all.ticks += d.ticks
				all.overruns += d.overruns
				elapsed += d.last.Sub(d.first)
				all.work = append(all.work, d.work...)
				all.transit = append(all.transit, d.transit...)
				all.install = append(all.install, d.install...)
				all.callbacks = append(all.callbacks, d.callbacks...)
				all.engine = append(all.engine, d.engine...)
			}
			if len(all.work) != b.N {
				b.Fatalf("observed %d of %d arrival ticks", len(all.work), b.N)
			}
			reportDurations(b, "arrival", all.work)
			reportDurations(b, "engine", all.engine)
			reportDurations(b, "callbacks", all.callbacks)
			reportDurations(b, "transit", all.transit)
			reportDurations(b, "install", all.install)
			reportDurations(b, "idle-peer", observed[2].work)
			b.ReportMetric(float64(all.overruns), "overruns")
			b.ReportMetric(float64(all.ticks), "ticks")
			b.ReportMetric(float64(len(all.work)), "completed")
			if elapsed > 0 {
				b.ReportMetric(float64(all.ticks-2)/elapsed.Seconds(), "Hz")
			}
		})
	}
}

// BenchmarkIdleMeshTick checks the allocation cost of a quiet Worker.
func BenchmarkIdleMeshTick(b *testing.B) {
	s, err := NewPartitionedServer(ServerConfig{CellSize: 8}, threeRegions())
	if err != nil {
		b.Fatal(err)
	}
	w := s.Workers()[0]
	step := func() {
		if err := w.step(.02, 20*time.Millisecond); err != nil {
			b.Fatal(err)
		}
	}
	for range 20 {
		step()
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		step()
	}
}
