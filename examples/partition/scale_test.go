package partition_test

import (
	"context"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"os"
	"runtime"
	"runtime/metrics"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	client "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/client"
	game "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	c "github.com/demiurgos-hub/golem-engine/golem-go-client"
)

// This diagnostic intentionally includes both endpoints on the same host.
// Bytes count entity payloads delivered to the real client decoder.
func TestScaling(t *testing.T) {
	if os.Getenv("GOLEM_PARTITION_SCALE") != "1" {
		t.Skip("opt-in scaling diagnostic")
	}
	original := log.Writer()
	defer log.SetOutput(original)
	log.SetOutput(io.Discard)
	for _, n := range []int{1, 2, 4, 6} {
		runScale(t, n)
	}
}

func cpuSeconds() float64 {
	samples := []metrics.Sample{{Name: "/cpu/classes/total:cpu-seconds"}, {Name: "/cpu/classes/idle:cpu-seconds"}}
	metrics.Read(samples)
	return samples[0].Value.Float64() - samples[1].Value.Float64()
}

func runScale(t *testing.T, n int) {
	const clientsPerWorker = 16
	const actors = 160
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	cfg := golem.ServerConfig{Addr: addr, TickRate: 50, CellSize: 4, Transport: golem.TransportWebSocket, StateUpdateLane: golem.StateUpdateLaneStream}
	layout := golem.PartitionConfig{Bounds: golem.Bounds{Min: golem.Point{X: -15, Y: -20}, Max: golem.Point{X: float64(n)*30 - 15, Y: 20}}, WorkerFOI: 12}
	for i := range n {
		layout.Sites = append(layout.Sites, golem.Point{X: float64(i * 30)})
	}
	s, err := golem.NewPartitionedServer(cfg, layout)
	if err != nil {
		t.Fatal(err)
	}
	var bytes atomic.Int64
	elapsed := make([][]time.Duration, n)
	var measuring atomic.Bool
	var maxQueue atomic.Int64
	for i, w := range s.Workers() {
		game.NewWorkerRuntime(w)
		for j := range actors {
			x, y := float32(i*30+j%20-10), float32(j/20-4)
			if j == 0 && n > 1 {
				x = float32((i/2)*60 + 15)
			}
			if err = w.CreateEntity(game.NewSyncedWalker(x, y, 0, 0)); err != nil {
				t.Fatal(err)
			}
		}
		w.OnConnect(func(sess *golem.Session) {
			e := game.NewSyncedWalker(float32(i*30+6), 0, 0, 1)
			if e := w.SpawnAvatar(sess, e, golem.AvatarOptions{FOIRadius: 10, FOIMargin: 1}); e != nil {
				t.Error(e)
			}
		})
		w.OnTick(func(_ float64, w *golem.Worker) {
			for _, e := range w.All() {
				walker := e.(*game.SyncedWalker)
				walker.SetSteps(walker.Steps() + 1)
				if n > 1 && (e.EntityID()-1)%actors == 0 && e.EntityID() <= int64(actors*n) {
					center := float32((int(e.EntityID()-1)/actors/2)*60 + 15)
					walker.SetPosition(center+2*float32(math.Sin(float64(walker.Steps())*.15)), 0)
				}
			}
		})
		w.OnTickEnd(func(_ uint64, d time.Duration) {
			if measuring.Load() {
				elapsed[i] = append(elapsed[i], d)
				if q := int64(w.Stats().Pending); q > maxQueue.Load() {
					maxQueue.Store(q)
				}
			}
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	if err = s.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n*clientsPerWorker; i++ {
		gc := c.NewGameClient(c.GameClientOptions{EntityManager: client.NewEntityManager(), DecodeEntity: func(b []byte) (any, error) {
			bytes.Add(int64(len(b)))
			msg := new(client.EntityUpdate)
			return msg, msg.Unmarshal(b)
		}})
		if err = gc.Connect(ctx, c.ConnectOptions{Transport: c.TransportWebSocket, URL: "ws://" + addr + "/ws"}); err != nil {
			t.Fatal(err)
		}
		defer gc.Disconnect()
	}
	time.Sleep(time.Second)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	cpu := cpuSeconds()
	start := time.Now()
	bytes.Store(0)
	measuring.Store(true)
	time.Sleep(5 * time.Second)
	measuring.Store(false)
	seconds := time.Since(start).Seconds()
	count := bytes.Load()
	runtime.GC()
	runtime.ReadMemStats(&after)
	cpu = cpuSeconds() - cpu
	if s.SessionCount() != n*clientsPerWorker {
		t.Errorf("sessions dropped, have %d", s.SessionCount())
	}
	cancel()
	if err = <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var samples []time.Duration
	var transfers, refused, retries, coalesced uint64
	var slowest time.Duration
	for i, w := range s.Workers() {
		samples = append(samples, elapsed[i]...)
		st := w.Stats()
		transfers += st.Transfers
		refused += st.Rejected
		coalesced += st.Coalesced
		retries += st.Retries
		slowest = max(slowest, st.MaxHandoff)
	}
	if len(samples) == 0 {
		t.Fatal("no samples")
	}
	slices.Sort(samples)
	t.Logf("workers=%d clients=%d seconds=%.3f mean_Hz=%.2f samples=%d p99=%s CPU_est_cores=%.2f alloc_MiB_s=%.2f payload_Mbps=%.2f max_pending=%d retries=%d coalesced=%d rejected=%d transfers=%d max_handoff=%s",
		n, n*clientsPerWorker, seconds, float64(len(samples))/seconds/float64(n), len(samples), samples[len(samples)*99/100], cpu/seconds, float64(after.TotalAlloc-before.TotalAlloc)/1048576/seconds, float64(count)*8e-6/seconds, maxQueue.Load(), retries, coalesced, refused, transfers, slowest)
}
