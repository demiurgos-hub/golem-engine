package golem

import (
	"context"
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
			b.Run(fmt.Sprintf("workers=%d/reuse=%t", n, reuse), func(b *testing.B) { benchmarkPartitionSnapshot(b, n, reuse) })
		}
	}
}

func benchmarkPartitionSnapshot(b *testing.B, n int, reuse bool) {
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
		ticks, captures []time.Duration
		first, last     time.Time
	}
	samples := make([]sample, n)
	var measuring atomic.Bool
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
		w.OnTick(func(_ float64, w *Worker) {
			for j := range 160 / n {
				entities[(int(w.Tick())*160/n+j)%len(entities)].change()
			}
		})
		w.OnTickEnd(func(_ uint64, wall time.Duration) {
			if !measuring.Load() {
				return
			}
			m := &samples[i]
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
	s.gateway.snapshots.testHookFreeze = func(w *Worker) (workerSnapshot, error) {
		start := time.Now()
		part, err := w.freezeSnapshot()
		if measuring.Load() {
			m := &samples[w.ID()]
			m.captures = append(m.captures, time.Since(start))
		}
		return part, err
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
		src, dst := ws[i%n], ws[(i+1)%n]
		var transfer chan (<-chan error)
		if n > 1 {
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
		saveTime += time.Since(start)
		if n > 1 {
			peakQueue = max(peakQueue, dst.Stats().Pending)
			if err := <-<-transfer; err != nil {
				b.Fatal(err)
			}
			handoff += src.Stats().LastHandoff
		}
	}
	b.StopTimer()
	measuring.Store(false)
	stop()
	var ticks, captures []time.Duration
	var elapsed time.Duration
	var periods, overruns int
	for i, w := range ws {
		m := samples[i]
		retries += w.Stats().Retries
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
	slices.Sort(ticks)
	slices.Sort(captures)
	b.ReportMetric(float64(ticks[(len(ticks)*99+99)/100-1].Nanoseconds())/1e6, "tick-p99-ms")
	b.ReportMetric(float64(captures[(len(captures)*99+99)/100-1].Nanoseconds())/1e6, "freeze-p99-ms")
	b.ReportMetric(float64(overruns), "overruns")
	b.ReportMetric(float64(len(ticks)), "ticks")
	if elapsed > 0 {
		b.ReportMetric(float64(periods)/elapsed.Seconds(), "Hz")
	}
	b.ReportMetric(float64(written)/1e6/ioTime.Seconds(), "write-MB/s")
	b.ReportMetric(saveTime.Seconds()*1e3/float64(b.N), "save-ms")
	if n > 1 {
		b.ReportMetric(handoff.Seconds()*1e3/float64(b.N), "handoff-ms")
		b.ReportMetric(float64(peakQueue), "max-pending-at-save")
		b.ReportMetric(float64(retries), "retries")
	}
}
