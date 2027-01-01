// Compiled into golem only by the generated-entity benchmark overlay.
package golem

import (
	"math/rand/v2"
	"time"
	"unsafe"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

// MovementBenchDriver holds in-memory sessions and deterministic feedback counters.
type MovementBenchDriver struct {
	server      *Server
	Source      *Worker
	Record      func([]byte, uint64, uint64)
	Reliable    func([]byte)
	Packet      func(token uint64, delivered bool)
	Feedback    func(token uint64)
	Reorder     bool
	peers       []*Session
	loss        float64
	random      []*rand.Rand
	ackTicks    uint64
	pending     [][]feedback
	StreamBytes int
	Lost        int
	RefreshACKs int
}

type feedback struct {
	tracker    *eventualStateTracker
	result     golemnet.EventualStateDelivery
	refresh    bool
	transition uint64
}

// NewMovementBenchDriver attaches peers to the first four generated entities.
func NewMovementBenchDriver(s *Server, ackTicks int, lossPercent float64) *MovementBenchDriver {
	return NewMovementBenchAudience(s, ackTicks, lossPercent, 4)
}

// NewMovementBenchAudience attaches one observer per consecutive entity.
func NewMovementBenchAudience(s *Server, ackTicks int, lossPercent float64, peers int) *MovementBenchDriver {
	d := &MovementBenchDriver{server: s, peers: make([]*Session, peers), random: make([]*rand.Rand, peers), loss: lossPercent / 100, ackTicks: uint64(ackTicks)}
	if ackTicks > 0 {
		// The longest delay lands back in the slot just drained by Report.
		d.pending = make([][]feedback, ackTicks+2)
	}
	for i := range d.pending {
		d.pending[i] = make([]feedback, 0, 64)
	}
	for i := range d.peers {
		sid := int64(i + 1)
		d.random[i] = rand.New(rand.NewPCG(42, uint64(sid)))
		d.peers[i] = s.listener.MovementBenchPeer(sid)
		if s.Partitioned() {
			s.worker.routeSession(&sessionRoute{session: d.peers[i]})
		}
		s.AssignFOI(sid, int64(65536+i), 16, 2)
	}
	return d
}

func (d *MovementBenchDriver) apply(f feedback) {
	if f.refresh {
		if !f.tracker.receiptPending || f.tracker.receiptTransition != f.transition {
			panic("unexpected refresh receipt")
		}
		f.tracker.acknowledgeRefresh(f.transition)
		d.RefreshACKs++
		return
	}
	if d.Feedback != nil {
		d.Feedback(f.result.Token)
	}
	f.tracker.applySingleFeedback(f.result, d.server.reg, nil, nil)
}

// MaskBuilds counts actual outstanding-mask index builds across peers.
func (d *MovementBenchDriver) MaskBuilds() uint64 {
	if m := d.server.eventualScratch.outstanding; m != nil {
		return m.generation
	}
	return 0
}

// Report advances a full reporting period including quiet simulation steps.
func (d *MovementBenchDriver) Report(hz int, move func()) (int, int) {
	s := d.server
	packets, bytes := 0, 0
	for step := range 60 / hz {
		tick := s.tick + 1
		if d.Source == nil {
			s.tick = tick
			s.replicationTick.Store(tick)
		}
		var normal, packet *[]feedback
		if d.ackTicks != 0 {
			size := uint64(len(d.pending))
			due := &d.pending[tick%size]
			for _, f := range *due {
				d.apply(f)
			}
			*due = (*due)[:0]
			normal = &d.pending[(tick+d.ackTicks)%size]
			packet = normal
			if d.Reorder && tick%12 == 0 {
				packet = &d.pending[(tick+d.ackTicks+2)%size]
			}
		}
		if d.Source != nil {
			root := s.gateway.root
			root.tick = tick
			root.beginServerTick()
			d.Source.movementStep.Store(tick)
			s.worker.movementStep.Store(tick)
		} else {
			s.beginServerTick()
		}
		if step == 0 {
			move()
		}
		if d.Source != nil {
			if err := d.Source.step(1.0/60, time.Second/60); err != nil {
				panic(err)
			}
			if err := s.worker.step(1.0/60, time.Second/60); err != nil {
				panic(err)
			}
		} else {
			s.movementBatch = s.MovementTick()
			if err := s.runInterestTick(); err != nil {
				panic(err)
			}
			s.sendServerTickHeartbeats()
		}
		for i, peer := range d.peers {
			tracker := s.eventualTracker(peer.ID)
			queue := func(slot *[]feedback, f feedback) {
				if slot == nil {
					d.apply(f)
				} else {
					*slot = append(*slot, f)
				}
			}
			k, l, stream, marker := peer.MovementBenchInspect(func(tok uint64) {
				delivered := d.loss == 0 || d.random[i].Float64() >= d.loss
				if d.Packet != nil {
					d.Packet(tok, delivered)
				}
				if !delivered {
					d.Lost++
				}
				queue(packet, feedback{tracker: tracker, result: golemnet.EventualStateDelivery{Token: tok, Delivered: delivered}})
			}, defaultRefreshMarker, d.Record, d.Reliable)
			if marker {
				queue(normal, feedback{tracker: tracker, refresh: true, transition: tracker.receiptTransition})
			}
			packets += k
			bytes += l
			d.StreamBytes += stream
		}
	}
	return packets, bytes
}

// TrackingBytes reports retained token and field arrays on the first peer.
func (d *MovementBenchDriver) TrackingBytes() int {
	t := d.server.eventualTracker(d.peers[0].ID)
	return cap(t.inFlight)*int(unsafe.Sizeof(eventualInFlightEntry{})) + cap(t.inFlightBuf)*int(unsafe.Sizeof(eventualStateChange{}))
}
