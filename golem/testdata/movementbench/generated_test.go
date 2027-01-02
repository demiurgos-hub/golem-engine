package server

import (
	"encoding/binary"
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

func benchWorld(t testing.TB, n int, path string, ackTicks int, loss float64) (*golem.MovementBenchDriver, []*SyncedMover) {
	t.Helper()
	return benchAudience(t, n, path, ackTicks, loss, 4)
}

func benchAudience(t testing.TB, n int, path string, ackTicks int, loss float64, peers int) (*golem.MovementBenchDriver, []*SyncedMover) {
	t.Helper()
	cfg := golem.ServerConfig{TickRate: 60, CellSize: 8, Transport: golem.TransportWebTransport, StateUpdateLane: golem.StateUpdateLaneDatagram, SendServerTicks: clock}
	configure(&cfg)
	var s, receiving *golem.Server
	var source *golem.Worker
	if path == "neighbor" {
		root, err := golem.NewPartitionedServer(cfg, golem.PartitionConfig{Bounds: golem.Bounds{Min: golem.Point{X: -50, Y: -50}, Max: golem.Point{X: 50, Y: 50}}, Sites: []golem.Point{{X: -25}, {X: 25}}, WorkerFOI: 20})
		if err != nil {
			t.Fatal(err)
		}
		source = root.Workers()[1]
		NewWorkerRuntime(source)
		NewWorkerRuntime(root.Workers()[0])
		s, receiving = source.Server, root.Workers()[0].Server
	} else {
		s, _ = NewServer(cfg)
		receiving = s
	}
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
			t.Fatal(err)
		}
	}
	d := golem.NewMovementBenchAudience(receiving, ackTicks, loss, peers)
	d.Source = source
	return d, movers
}

// Check actual delivery, including the ring wrap that used to shorten reordered delays.
func TestMovementBenchACKOrder(t *testing.T) {
	for _, delay := range []int{0, 1, 3, 6} {
		for _, reorder := range []bool{false, true} {
			d, movers := benchAudience(t, 1, "direct", delay, 0, 1)
			d.Reorder = reorder
			sent := map[uint64]int{}
			var tick int
			var got []int
			d.Packet = func(token uint64, _ bool) { sent[token] = tick }
			d.Feedback = func(token uint64) {
				origin, ok := sent[token]
				if !ok {
					t.Fatal("unmatched token", token)
				}
				delete(sent, token)
				want := origin + delay
				if reorder && delay > 0 && origin%12 == 0 {
					want += 2
				}
				if tick != want {
					t.Fatalf("delay %d reorder %v: sent %d, received %d, want %d", delay, reorder, origin, tick, want)
				}
				if origin == 12 || origin == 13 {
					got = append(got, origin)
				}
			}
			for tick = 1; tick <= 22; tick++ {
				d.Report(60, func() { movers[0].SetHealth(float32(tick)) })
			}
			want := []int{12, 13}
			if reorder && delay > 0 {
				want = []int{13, 12}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("delay %d reorder %v: ACK order %v, want %v", delay, reorder, got, want)
			}
		}
	}
}

func TestMovementBenchRecovery(t *testing.T) {
	if !hasPadding || paced {
		t.Skip("requires --oversized-field")
	}
	for _, path := range []string{"direct", "wrapped"} {
		for _, delay := range []int{0, 4} {
			d, movers := benchWorld(t, 4, path, delay, 0)
			d.Report(60, func() {})
			// Only one mover changes, so one packet per peer proves recovery.
			e := movers[3]
			for tick := range 24 {
				packets, _ := d.Report(60, func() {
					e.SetYaw(float32(tick + 1))
					if tick%12 == 0 {
						setPadding(e, make([]byte, 1200+tick))
					}
				})
				wantACKs, wantPackets := 4*(tick/12), 0
				if tick%12 >= delay {
					wantACKs += 4
					if tick%12 != 0 {
						wantPackets = 4
					}
				}
				if d.RefreshACKs != wantACKs || packets != wantPackets {
					t.Fatalf("%s delay %d tick %d: receipts %d/%d packets %d/%d", path, delay, tick, d.RefreshACKs, wantACKs, packets, wantPackets)
				}
			}
		}
	}
}

func BenchmarkGenerated(b *testing.B) {
	if paced {
		b.Skip("use BenchmarkMovementRate for scheduled publication")
	}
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
	if oversized && !hasPadding {
		b.Fatal("oversized reports require --oversized-field")
	}
	var loss float64
	if v := os.Getenv("GOLEM_LOSS_PERCENT"); v != "" {
		var err error
		loss, err = strconv.ParseFloat(v, 64)
		if err != nil || !(loss >= 0 && loss <= 100) {
			b.Fatal("GOLEM_LOSS_PERCENT must be 0..100")
		}
	}
	for _, path := range []string{"direct", "wrapped"} {
		for _, hz := range []int{20, 60} {
			for _, n := range []int{50, 100, 200} {
				b.Run(fmt.Sprintf("%s/%dHz/%d", path, hz, n), func(b *testing.B) {
					d, movers := benchWorld(b, n, path, ackTicks, loss)
					x := float32(1)
					report := 0
					padding := [2][]byte{make([]byte, 1200), make([]byte, 1201)}
					move := func() {
						report++
						x = 3 - x
						for i, e := range movers {
							e.SetPosition3D(x, x, x)
							// The fallback probe repeats its whole movement mask so
							// the first report after a receipt can use a datagram.
							if !sparse || i == n-1 || (i+report)%3 == 0 {
								e.SetYaw(x)
							}
							if sparse && i != n-1 && (i+report)%5 == 0 {
								e.SetA(x)
							}
						}
						if oversized && report%20 == 0 {
							setPadding(movers[n-1], padding[(report/20)%2])
						}
					}
					for range max(64, ackTicks+8) {
						d.Report(hz, move)
					}
					packets, bytes := d.Report(hz, move)
					want := (n + 35) / 36
					timedPeers := 0
					if timed {
						timedPeers = 4
					}
					if !sparse && !oversized && loss == 0 && (packets != 4*want || bytes != 4*(n*32+want*30)+4*want*timedPeers) {
						b.Fatalf("unexpected packing %d %d", packets, bytes)
					}
					if ackTicks > 60/hz && d.MaskBuilds() == 0 && loss == 0 {
						b.Fatal("missing overlap")
					}
					indexes := d.MaskBuilds()
					d.StreamBytes, d.Lost, d.RefreshACKs = 0, 0, 0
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
					if oversized && loss == 0 && ackTicks < 20*60/hz && b.N%20 == 0 && d.RefreshACKs != 4*(b.N/20) {
						b.Fatalf("expected one receipt per fallback per peer, got %d in %d reports", d.RefreshACKs, b.N)
					}
					b.ReportMetric(float64(cpu)/float64(b.N), "cpu-ns/op")
					b.ReportMetric(float64(d.MaskBuilds()-indexes)/float64(b.N), "indexes/op")
					b.ReportMetric(float64(d.StreamBytes*hz)/float64(b.N*4), "stream-B/s/client")
					b.ReportMetric(float64(d.RefreshACKs)/float64(b.N*4), "refresh-acks/op/client")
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

// Tests a complete cycle with real generated XYZ records and production ACKs.
func TestMovementBenchCadence(t *testing.T) {
	if !paced {
		t.Skip("requires paced bindings")
	}
	for _, path := range []string{"direct", "wrapped"} {
		for _, hz := range []int{10, 15, 20, 24, 30, 60} {
			d, movers := benchWorld(t, 60, path, 4, 0)
			d.Report(60, func() {})
			for _, e := range movers {
				setRate(e, hz)
			}
			total := 0
			for tick := 1; tick <= 60; tick++ {
				d.Report(60, func() {
					x := float32(tick) / 60
					for _, e := range movers {
						e.SetPosition3D(x, x, x)
						e.SetYaw(x)
					}
				})
				total += movers[0].Server().ReplicationStats().DeltasFlushed
			}
			if total != len(movers)*hz {
				t.Fatalf("%s %d Hz: %d records", path, hz, total)
			}
		}
	}
}

// Every iteration performs one 60 Hz simulation tick. The legacy timed mode
// supplies the unthrottled baseline with the same setters, audience and clock.
func BenchmarkMovementRate(b *testing.B) {
	if !timed || hasPadding {
		b.Skip("use timed or paced")
	}
	rates := []int{60}
	if paced {
		rates = []int{10, 15, 20, 30, 60}
	}
	for _, path := range []string{"direct", "wrapped"} {
		for _, world := range []struct{ n, peers int }{{200, 4}, {2048, 64}} {
			for _, hz := range rates {
				b.Run(fmt.Sprintf("%s/%dmovers/%dpeers/%dHz", path, world.n, world.peers, hz), func(b *testing.B) {
					d, movers := benchAudience(b, world.n, path, 0, 0, world.peers)
					s := movers[0].Server()
					for _, e := range movers {
						setRate(e, hz)
					}
					tick := 0
					move := func() {
						tick++
						x := 1 + float32(tick%64)/64
						for _, e := range movers {
							e.SetPosition3D(x, x, x)
							e.SetYaw(x)
						}
					}
					for range 64 {
						d.Report(60, move)
					}
					times := make([]time.Duration, b.N)
					low, high, records, packets, bytes := world.n, 0, 0, 0, 0
					b.ReportAllocs()
					b.ResetTimer()
					start := processCPU()
					for i := range b.N {
						before := time.Now()
						p, l := d.Report(60, move)
						times[i] = time.Since(before)
						count := s.ReplicationStats().DeltasFlushed
						low, high = min(count, low), max(count, high)
						records += count
						packets += p
						bytes += l
					}
					cpu := processCPU() - start
					b.StopTimer()
					if world.n >= 2048 && high*6000 > world.n*hz*115 || b.N%60 == 0 && records != b.N/60*world.n*hz {
						b.Fatalf("publication distribution %d..%d total %d", low, high, records)
					}
					slices.Sort(times)
					for _, p := range []int{50, 95, 99} {
						b.ReportMetric(float64(times[(b.N-1)*p/100]), fmt.Sprintf("p%d-ns", p))
					}
					b.ReportMetric(float64(cpu)/float64(b.N), "cpu-ns/tick")
					b.ReportMetric(float64(low), "min-records/tick")
					b.ReportMetric(float64(high), "max-records/tick")
					b.ReportMetric(float64(records)/float64(b.N), "records/tick")
					b.ReportMetric(float64(unsafe.Sizeof(SyncedMover{})), "B/entity")
					b.ReportMetric(float64(bytes*60)/float64(b.N*world.peers), "B/s/client")
					b.ReportMetric(float64(packets*60)/float64(b.N*world.peers), "packets/s/client")
				})
			}
		}
	}
}

func TestMovementBenchSchedulingAllocations(t *testing.T) {
	if !paced {
		t.Skip("requires paced bindings")
	}
	d, movers := benchWorld(t, 4, "direct", 0, 0)
	d.Report(60, func() {})
	// Probe the generated scheduler and encoder independently of transport queues.
	var buf [256]byte
	x := float32(0)
	for _, hz := range []int{1, 60} {
		e := movers[0]
		setRate(e, hz)
		allocations := testing.AllocsPerRun(1000, func() {
			x++
			e.SetPosition3D(x, x, x)
			_, mask, err := e.Golem_AppendCompactFlushUpdate(buf[:0], nil)
			if err != nil || (mask != 0) != (hz == 60) {
				panic("unexpected scheduled mask")
			}
		})
		if allocations != 0 {
			t.Fatalf("%d Hz: %f allocations", hz, allocations)
		}
	}
}

// Count encoded pose and health fields, including ordered fallback frames.
// Every subject writes XYZ, yaw and (when enabled) health every simulation step.
type deliveryCounts struct{ poses, health, stream int }

func (c *deliveryCounts) record(data []byte, _ uint64, sample uint64) {
	_, n := binary.Uvarint(data)
	_, k := binary.Uvarint(data[n:])
	mask, _ := binary.Uvarint(data[n+k:])
	if mask&(moverFieldPosX|moverFieldPosY|moverFieldPosZ|moverFieldYaw) != 0 {
		if sample == 0 {
			panic("untimed movement")
		}
		c.poses++
	}
	if mask&moverFieldHealth != 0 {
		c.health++
	}
}
func (c *deliveryCounts) reliable(frame []byte) {
	if len(frame) == 0 || frame[0] != 10 {
		return
	}
	size, n := binary.Uvarint(frame[1:])
	var u EntityUpdate
	if err := u.Unmarshal(frame[1+n : 1+n+int(size)]); err != nil {
		panic(err)
	}
	c.stream++
	switch p := u.Payload.(type) {
	case *EntityUpdate_MoverState:
		c.poses++
		c.health++
	case *EntityUpdate_MoverDelta:
		d := p.MoverDelta
		if d.PosX != nil || d.PosY != nil || d.PosZ != nil || d.Yaw != nil {
			c.poses++
		}
		if d.Health != nil {
			c.health++
		}
	}
}

func deliveryTrial(t testing.TB, path string, n, peers, hz, delay int, loss float64, reorder bool) (*golem.MovementBenchDriver, func(), *deliveryCounts) {
	d, movers := benchAudience(t, n, path, delay, loss, peers)
	for _, e := range movers {
		setRate(e, hz)
	}
	c := new(deliveryCounts)
	d.Record, d.Reliable, d.Reorder = c.record, c.reliable, reorder
	tick := 0
	move := func() {
		tick++
		x := 1 + float32(tick%64)/64
		for _, e := range movers {
			e.SetPosition3D(x, x, x)
			e.SetYaw(x)
			e.SetHealth(x)
		}
	}
	for range 24 {
		d.Report(60, move)
	}
	*c = deliveryCounts{}
	d.StreamBytes, d.Lost = 0, 0
	return d, move, c
}

func TestMovementBenchDelivery(t *testing.T) {
	if !paced {
		t.Skip("requires paced bindings")
	}
	for _, path := range []string{"direct", "wrapped", "neighbor"} {
		for _, delay := range []int{3, 6} {
			d, move, c := deliveryTrial(t, path, 60, 4, 20, delay, 0, true)
			for range 60 {
				d.Report(60, move)
			}
			if c.poses != 20*60*4 || c.health != 60*60*4 || c.stream != 0 {
				t.Fatal(path, delay, *c)
			}
		}
	}
}

func resetInterpolation(e *SyncedMover) {
	// This fixture also compiles against bindings generated without a rate.
	any(e).(interface{ ResetMovementInterpolation() }).ResetMovementInterpolation()
}

// BenchmarkMovementTeleport isolates reliable reset delivery to a shared audience.
// The baseline world is stationary and all peers immediately acknowledge each batch.
func BenchmarkMovementTeleport(b *testing.B) {
	if !paced || hasPadding {
		b.Skip("requires paced scalar bindings")
	}
	const peers = 64
	for _, group := range []int{1, 64} {
		b.Run(fmt.Sprintf("%dteleports", group), func(b *testing.B) {
			d, movers := benchAudience(b, 2048, "direct", 0, 0, peers)
			d.Report(60, func() {})
			tick := 0
			move := func() {
				tick++
				x := 1 + float32(tick%64)/64
				for _, e := range movers[:group] {
					e.SetPosition3D(x, x, x)
					resetInterpolation(e)
				}
			}
			for range 32 {
				d.Report(60, move)
			}
			var size, frames int
			d.Reliable = func(frame []byte) {
				if frame[0] == 10 {
					size += len(frame)
					frames++
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if n, _ := d.Report(60, move); n != 0 {
					b.Fatalf("unexpected datagrams: %d", n)
				}
			}
			b.StopTimer()
			if frames != b.N*group*peers {
				b.Fatalf("received %d full states", frames)
			}
			b.ReportMetric(float64(size)/float64(frames), "B/reset/peer")
		})
	}
}

// Even after a teleport the ordinary compact format and cadence must be
// identical to a world that took the same steps without a reset.
func TestMovementBenchAfterTeleport(t *testing.T) {
	if !paced || hasPadding {
		t.Skip("requires paced scalar bindings")
	}
	const n, peers, delay = 60, 4, 6
	for _, path := range []string{"direct", "wrapped", "neighbor"} {
		var reference [60]int
		for _, reset := range []bool{false, true} {
			d, movers := benchWorld(t, n, path, delay, 0)
			var counts deliveryCounts
			d.Record, d.Reliable, d.Reorder = counts.record, counts.reliable, true
			step := func(tick int) int {
				packets, size := d.Report(60, func() {
					x := 1 + float32(tick%64)/64
					for _, e := range movers {
						e.SetPosition3D(x, x, x)
						e.SetYaw(x)
						e.SetHealth(x)
						if reset && tick == 12 {
							resetInterpolation(e)
						}
					}
				})
				if reset && tick >= 12 && tick < 12+delay && packets != 0 {
					t.Fatalf("%s tick %d sent %d packets before the reset receipt", path, tick, packets)
				}
				return size
			}
			for tick := range 36 {
				step(tick)
			}
			if reset && d.RefreshACKs < peers {
				t.Fatal(path, "missing reset receipts")
			}
			counts = deliveryCounts{}
			for tick := range reference {
				size := step(36 + tick)
				if !reset {
					reference[tick] = size
				} else if size != reference[tick] {
					t.Fatalf("%s tick %d: %d bytes after reset, expected %d", path, tick, size, reference[tick])
				}
			}
			if counts.poses != 20*n*peers || counts.health != 60*n*peers || counts.stream != 0 {
				t.Fatal(path, reset, counts)
			}
		}
	}
}

func BenchmarkMovementDelivery(b *testing.B) {
	if !paced || hasPadding {
		b.Skip("requires paced scalar bindings")
	}
	const peers, n = 64, 2048
	for _, trial := range []struct {
		path    string
		delay   int
		loss    float64
		reorder bool
	}{
		{"direct", 3, 0, false}, {"direct", 6, 0, false}, {"wrapped", 6, 0, false}, {"neighbor", 6, 0, false},
		{"direct", 6, 0, true}, {"direct", 6, 1, false}, {"neighbor", 6, 1, false},
	} {
		for _, hz := range []int{10, 15, 20, 30, 60} {
			b.Run(fmt.Sprintf("%s/ack%d/loss%g/reorder%t/%dHz", trial.path, trial.delay, trial.loss, trial.reorder, hz), func(b *testing.B) {
				d, move, c := deliveryTrial(b, trial.path, n, peers, hz, trial.delay, trial.loss, trial.reorder)
				times := make([]time.Duration, b.N)
				packets, size := 0, 0
				b.ReportAllocs()
				b.ResetTimer()
				cpu := processCPU()
				for i := range b.N {
					before := time.Now()
					k, l := d.Report(60, move)
					times[i] = time.Since(before)
					packets += k
					size += l
				}
				cpu = processCPU() - cpu
				b.StopTimer()
				if trial.loss == 0 && (c.health != n*peers*b.N || c.stream != 0 || b.N%60 == 0 && c.poses != n*peers*hz*(b.N/60)) {
					b.Fatalf("unexpected delivery %+v", c)
				}
				slices.Sort(times)
				factor := 60 / float64(peers*b.N)
				b.ReportMetric(float64(cpu)/float64(b.N), "cpu-ns/tick")
				b.ReportMetric(float64(times[(b.N-1)*95/100]), "p95-ns")
				b.ReportMetric(float64(times[(b.N-1)*99/100]), "p99-ns")
				b.ReportMetric(float64(c.poses)*factor/n, "poses/s/mover")
				b.ReportMetric(float64(c.health)*factor/n, "health/s/mover")
				b.ReportMetric(float64(c.stream)*factor, "reliable/s/peer")
				b.ReportMetric(float64(size+d.StreamBytes)*factor, "B/s/peer")
				b.ReportMetric(float64(packets)*factor, "packets/s/peer")
				b.ReportMetric(float64(d.Lost)*factor, "lost/s/peer")
				b.ReportMetric(float64(d.TrackingBytes()), "tracker-B/peer")
			})
		}
	}
}
