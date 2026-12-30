// From the module root, run go test -overlay=golem/testdata/movementbench/overlay.json ./golem -run ^$ -bench MovementReplication -benchmem
// This fixture counts state datagrams only. It models synchronized bursts of
// public XYZ and yaw changes and immediate in-order ACKs. No sockets or sleeps.
package golem

import (
	"encoding/binary"
	"fmt"
	"sync"
	"testing"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

type benchMover struct {
	slotTickEntity
	mu                sync.Mutex
	dirty, sampleTick uint64
}

func (e *benchMover) Golem_DirectFlushSelf() any { return e }
func (e *benchMover) Golem_MovementTime(mask uint64) (uint64, uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sampleTick, e.revision
}
func (e *benchMover) move(s *Server) {
	e.mu.Lock()
	e.revision = 65536 + (s.tick & 0xffff)
	e.dirty = 135
	e.sampleTick = s.MovementTick()
	e.handle.Mark()
	e.mu.Unlock()
}
func (e *benchMover) take(h *DirtyHandle) uint64 {
	e.flushMask, e.dirty = e.dirty, 0
	if h != nil && e.flushMask == 0 {
		h.ClearQueued()
	}
	return e.flushMask
}
func (e *benchMover) record(dst []byte, mask uint64) []byte {
	if mask == 0 {
		return dst
	}
	dst = binary.AppendUvarint(dst, uint64(e.id))
	dst = binary.AppendUvarint(dst, e.revision)
	dst = binary.AppendUvarint(dst, mask)
	for _, tag := range [...]byte{21, 29, 37, 77} {
		dst = append(dst, tag, 0, 0, 128, 63)
	}
	return dst
}
func (e *benchMover) Golem_AppendMovementFlush(dst []byte, h *DirtyHandle) ([]byte, uint64, uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	mask := e.take(h)
	return e.record(dst, mask), mask, e.sampleTick, nil
}
func (e *benchMover) Golem_AppendCompactFlushUpdate(dst []byte, h *DirtyHandle) ([]byte, uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	mask := e.take(h)
	return e.record(dst, mask), mask, nil
}
func (e *benchMover) Golem_AppendCompactDeltaMask(dst []byte, mask uint64) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.record(dst, mask), nil
}
func (e *benchMover) Golem_AppendFlushUpdate(dst []byte, h *DirtyHandle) ([]byte, uint64, error) {
	return e.Golem_AppendCompactFlushUpdate(dst, h)
}
func (e *benchMover) Golem_AppendDeltaMask(dst []byte, mask uint64) ([]byte, error) {
	return e.Golem_AppendCompactDeltaMask(dst, mask)
}
func (e *benchMover) FlushUpdate() ([]byte, error) {
	v, _, err := e.Golem_AppendFlushUpdate(nil, nil)
	return v, err
}
func (e *benchMover) MarshalDeltaMask(mask uint64) ([]byte, error) {
	return e.Golem_AppendDeltaMask(nil, mask)
}
func (e *benchMover) MarshalCompactDeltaMask(mask uint64) ([]byte, error) {
	return e.Golem_AppendCompactDeltaMask(nil, mask)
}

type benchWrapped struct{ *benchMover }

func BenchmarkMovementReplication(b *testing.B) {
	for _, path := range []string{"direct", "wrapped"} {
		for _, hz := range []int{20, 60} {
			for _, n := range []int{50, 100, 200} {
				for _, mode := range []string{"off", "clock", "timed"} {
					b.Run(fmt.Sprintf("%s/%dHz/%d/%s", path, hz, n, mode), func(b *testing.B) {
						cfg := ServerConfig{CellSize: 8, TickRate: 60, Transport: golemnet.TransportWebTransport, StateUpdateLane: StateUpdateLaneDatagram, SendServerTicks: mode != "off"}
						cfg.SendMovementSamples = mode == "timed"
						s := NewServer(cfg)
						movers := make([]benchMover, n)
						for i := range movers {
							e := &movers[i]
							e.id = int64(65536 + i)
							e.full = []byte{1}
							var entity Entity = e
							if path == "wrapped" {
								entity = &benchWrapped{e}
							}
							if err := s.CreateEntity(entity); err != nil {
								b.Fatal(err)
							}
						}
						var peers [4]*Session
						for i := range peers {
							sid := int64(i + 1)
							peers[i] = s.listener.MovementBenchPeer(sid, mode == "timed")
							s.AssignFOI(sid, movers[i].id, 16, 2)
						}
						run := func() (int, int) {
							packets, bytes := 0, 0
							for j := 0; j < 60/hz; j++ {
								s.tick++
								s.beginServerTick()
								if j == 0 {
									for i := range movers {
										movers[i].move(s)
									}
								}
								s.movementBatch = s.MovementTick()
								if err := s.runInterestTick(); err != nil {
									b.Fatal(err)
								}
								s.sendServerTickHeartbeats()
								for _, peer := range peers {
									tracker := s.eventualTracker(peer.ID)
									k, l := peer.MovementBenchDrain(func(tok uint64) {
										tracker.applySingleFeedback(golemnet.EventualStateDelivery{Token: tok, Delivered: true}, s.reg, nil, nil)
									})
									packets += k
									bytes += l
								}
							}
							return packets, bytes
						}
						for range 8 {
							run()
						}
						packets, bytes := run()
						want := (n + 35) / 36
						header := 30
						if mode == "timed" {
							header = 34
						}
						if packets != len(peers)*want || bytes != len(peers)*(n*32+want*header) {
							b.Fatalf("unexpected packet counts %d %d", packets, bytes)
						}
						b.ReportAllocs()
						b.ResetTimer()
						for i := 0; i < b.N; i++ {
							run()
						}
						b.StopTimer()
						b.ReportMetric(float64(bytes*hz/len(peers)), "B/s/client")
						b.ReportMetric(float64(packets*hz/len(peers)), "packets/s/client")
					})
				}
			}
		}
	}
}

// BenchmarkMovementPartitionStream compares parallel submission with
// stream stamps enabled and disabled. It reports the time to publish and drain the same 256
// stream sessions, with no transport goroutines or simulated network latency.
func BenchmarkMovementPartitionStream(b *testing.B) {
	for _, clock := range []bool{false, true} {
		b.Run(fmt.Sprintf("clock=%t", clock), func(b *testing.B) {
			parent, err := NewPartitionedServer(ServerConfig{CellSize: 8, TickRate: 60, StateUpdateLane: StateUpdateLaneStream, SendServerTicks: clock}, threeRegions())
			if err != nil {
				b.Fatal(err)
			}
			w := parent.Workers()[1]
			movers := make([]benchMover, 100)
			for i := range movers {
				e := &movers[i]
				e.id = int64(65536 + i)
				e.full = []byte{1}
				if err := w.CreateEntity(e); err != nil {
					b.Fatal(err)
				}
			}
			var peers [256]*Session
			for i := range peers {
				sid := int64(i + 1)
				peers[i] = parent.listener.MovementBenchPeer(sid, false)
				w.routeSession(&sessionRoute{session: peers[i]})
				if err := w.AssignFOI(sid, movers[0].id, 10, 1); err != nil {
					b.Fatal(err)
				}
			}
			run := func() {
				parent.tick++
				parent.beginServerTick()
				for i := range movers {
					movers[i].move(w.Server)
				}
				if err := w.step(1.0/60, 1_000_000_000/60); err != nil {
					b.Fatal(err)
				}
				for _, peer := range peers {
					peer.MovementBenchDrain(nil)
				}
			}
			for range 4 {
				run()
			}
			if got := w.ReplicationStats().StreamBatchedFrames; got != len(peers)*len(movers) {
				b.Fatalf("stream records %d", got)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				run()
			}
		})
	}
}
