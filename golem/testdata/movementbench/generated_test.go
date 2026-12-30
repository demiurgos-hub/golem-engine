package server

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
)

type wrapper struct{ *SyncedMover }

func BenchmarkGenerated(b *testing.B) {
	for _, path := range []string{"direct", "wrapped"} {
		for _, hz := range []int{20, 60} {
			for _, n := range []int{50, 100, 200} {
				b.Run(fmt.Sprintf("%s/%dHz/%d", path, hz, n), func(b *testing.B) {
					cfg := golem.ServerConfig{TickRate: 60, CellSize: 8, Transport: golem.TransportWebTransport, StateUpdateLane: golem.StateUpdateLaneDatagram, SendServerTicks: clock}
					configure(&cfg)
					s, _ := NewServer(cfg)
					movers := make([]*SyncedMover, n)
					for i := range movers {
						e := new(SyncedMover)
						e.ApplyState(&MoverState{EntityId: int64(65536 + i), Revision: 65536})
						movers[i] = e
						var entity golem.Entity = e
						if path == "wrapped" {
							entity = &wrapper{e}
						}
						if err := s.CreateEntity(entity); err != nil {
							b.Fatal(err)
						}
					}
					d := golem.NewMovementBenchDriver(s, timed, mixed)
					x := float32(1)
					move := func() {
						x = 3 - x
						for _, e := range movers {
							e.SetPosition3D(x, x, x)
							e.SetYaw(x)
						}
					}
					for range 8 {
						d.Report(hz, move)
					}
					packets, bytes := d.Report(hz, move)
					want := (n + 35) / 36
					if !mixed && (packets != 4*want || bytes != 4*(n*32+want*header)) {
						b.Fatalf("unexpected packing %d %d", packets, bytes)
					}
					b.ReportAllocs()
					b.ResetTimer()
					packets, bytes = 0, 0
					for i := 0; i < b.N; i++ {
						p, l := d.Report(hz, move)
						packets += p
						bytes += l
					}
					b.StopTimer()
					b.ReportMetric(float64(bytes*hz)/float64(b.N*4), "B/s/client")
					b.ReportMetric(float64(packets*hz)/float64(b.N*4), "packets/s/client")
					if os.Getenv("GOLEM_REPORT_LATENCY") == "1" {
						// Time a separate pass so the per-report clock stays outside ns/op.
						samples := make([]time.Duration, 10000)
						for i := range samples {
							start := time.Now()
							d.Report(hz, move)
							samples[i] = time.Since(start)
						}
						slices.Sort(samples)
						for _, p := range []int{50, 95, 99} {
							b.ReportMetric(float64(samples[p*len(samples)/100-1]), fmt.Sprintf("p%d-ns", p))
						}
					}
				})
			}
		}
	}
}
