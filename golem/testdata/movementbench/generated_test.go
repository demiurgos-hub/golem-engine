package server

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/demiurgos-hub/golem-engine/golem"
)

type wrapper struct{ *SyncedMover }

func processCPU() int64 {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		panic(err)
	}
	return u.Utime.Nano() + u.Stime.Nano()
}

func BenchmarkGenerated(b *testing.B) {
	ackTicks := 0
	if v := os.Getenv("GOLEM_ACK_TICKS"); v != "" {
		var err error
		ackTicks, err = strconv.Atoi(v)
		if err != nil || ackTicks < 0 || ackTicks > 60 {
			b.Fatal("GOLEM_ACK_TICKS must be 0..60")
		}
	}
	sparse := os.Getenv("GOLEM_SPARSE") == "1"
	oversized := os.Getenv("GOLEM_OVERSIZED") == "1"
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
					d := golem.NewMovementBenchDriver(s, timed, mixed, ackTicks)
					x := float32(1)
					report := 0
					padding := [2][]byte{make([]byte, 1200), make([]byte, 1201)}
					move := func() {
						report++
						x = 3 - x
						for i, e := range movers {
							e.SetPosition3D(x, x, x)
							if !sparse || (i+report)%3 == 0 {
								e.SetYaw(x)
							}
							if sparse && (i+report)%5 == 0 {
								e.SetA(x)
							}
						}
						if oversized && report%20 == 0 {
							movers[n-1].SetPadding(padding[(report/20)%2])
						}
					}
					for range max(64, ackTicks+8) {
						d.Report(hz, move)
					}
					packets, bytes := d.Report(hz, move)
					want := (n + 35) / 36
					if !mixed && !sparse && !oversized && (packets != 4*want || bytes != 4*(n*32+want*header)) {
						b.Fatalf("unexpected packing %d %d", packets, bytes)
					}
					if ackTicks > 60/hz && d.MaskBuilds() == 0 {
						b.Fatal("missing overlap")
					}
					indexes := d.MaskBuilds()
					d.StreamBytes, d.Lost = 0, 0
					b.ReportAllocs()
					b.ResetTimer()
					startCPU := processCPU()
					packets, bytes = 0, 0
					for i := 0; i < b.N; i++ {
						p, l := d.Report(hz, move)
						packets += p
						bytes += l
					}
					cpu := processCPU() - startCPU
					b.StopTimer()
					b.ReportMetric(float64(cpu)/float64(b.N), "cpu-ns/op")
					b.ReportMetric(float64(d.MaskBuilds()-indexes)/float64(b.N), "indexes/op")
					b.ReportMetric(float64(d.StreamBytes*hz)/float64(b.N*4), "stream-B/s/client")
					b.ReportMetric(100*float64(d.Lost)/float64(packets), "loss-%")
					b.ReportMetric(float64(unsafe.Sizeof(SyncedMover{})), "B/entity")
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
