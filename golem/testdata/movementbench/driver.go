// Compiled into golem only by the generated-entity benchmark overlay.
package golem

import (
	"math/rand/v2"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

// MovementBenchDriver holds in-memory sessions and deterministic feedback counters.
type MovementBenchDriver struct {
	server      *Server
	peers       []*Session
	loss        float64
	random      []*rand.Rand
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
func NewMovementBenchDriver(s *Server, timed, mixed bool, ackTicks int, lossPercent float64) *MovementBenchDriver {
	return NewMovementBenchAudience(s, timed, mixed, ackTicks, lossPercent, 4)
}

// NewMovementBenchAudience attaches one observer per consecutive entity.
func NewMovementBenchAudience(s *Server, timed, mixed bool, ackTicks int, lossPercent float64, peers int) *MovementBenchDriver {
	d := &MovementBenchDriver{server: s, peers: make([]*Session, peers), random: make([]*rand.Rand, peers), loss: lossPercent / 100, pending: make([][]feedback, ackTicks)}
	for i := range d.pending {
		d.pending[i] = make([]feedback, 0, 64)
	}
	for i := range d.peers {
		sid := int64(i + 1)
		d.random[i] = rand.New(rand.NewPCG(42, uint64(sid)))
		d.peers[i] = s.listener.MovementBenchPeer(sid, timed && (!mixed || i%2 == 0))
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
		s.tick++
		s.replicationTick.Store(s.tick)
		var due *[]feedback
		if len(d.pending) > 0 {
			due = &d.pending[s.tick%uint64(len(d.pending))]
			for _, f := range *due {
				d.apply(f)
			}
			*due = (*due)[:0]
		}
		s.beginServerTick()
		if step == 0 {
			move()
		}
		s.movementBatch = s.MovementTick()
		if err := s.runInterestTick(); err != nil {
			panic(err)
		}
		s.sendServerTickHeartbeats()
		for i, peer := range d.peers {
			tracker := s.eventualTracker(peer.ID)
			queue := func(f feedback) {
				if due == nil {
					d.apply(f)
				} else {
					*due = append(*due, f)
				}
			}
			k, l, stream, marker := peer.MovementBenchDrainAll(func(tok uint64) {
				delivered := d.loss == 0 || d.random[i].Float64() >= d.loss
				if !delivered {
					d.Lost++
				}
				queue(feedback{tracker: tracker, result: golemnet.EventualStateDelivery{Token: tok, Delivered: delivered}})
			}, defaultRefreshMarker)
			if marker {
				queue(feedback{tracker: tracker, refresh: true, transition: tracker.receiptTransition})
			}
			packets += k
			bytes += l
			d.StreamBytes += stream
		}
	}
	return packets, bytes
}
