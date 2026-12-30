// Compiled into golem only by the generated-entity benchmark overlay.
package golem

import golemnet "github.com/demiurgos-hub/golem-engine/golem/net"

// MovementBenchDriver holds four sessions and deterministic feedback counters.
type MovementBenchDriver struct {
	server      *Server
	peers       [4]*Session
	loss        bool
	sent        uint64
	pending     [][]feedback
	StreamBytes int
	Lost        int
}

type feedback struct {
	tracker *eventualStateTracker
	result  golemnet.EventualStateDelivery
}

// NewMovementBenchDriver attaches peers to the first four generated entities.
func NewMovementBenchDriver(s *Server, timed, mixed bool, ackTicks int) *MovementBenchDriver {
	d := &MovementBenchDriver{server: s, loss: mixed, pending: make([][]feedback, ackTicks)}
	for i := range d.pending {
		d.pending[i] = make([]feedback, 0, 64)
	}
	for i := range d.peers {
		sid := int64(i + 1)
		d.peers[i] = s.listener.MovementBenchPeer(sid, timed && (!mixed || i%2 == 0))
		s.AssignFOI(sid, int64(65536+i), 16, 2)
	}
	return d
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
		var due *[]feedback
		if len(d.pending) > 0 {
			due = &d.pending[s.tick%uint64(len(d.pending))]
			for _, f := range *due {
				f.tracker.applySingleFeedback(f.result, s.reg, nil, nil)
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
		for _, peer := range d.peers {
			tracker := s.eventualTracker(peer.ID)
			k, l, stream := peer.MovementBenchDrainAll(func(tok uint64) {
				d.sent++
				delivered := !d.loss || d.sent%100 != 0
				if !delivered {
					d.Lost++
				}
				result := golemnet.EventualStateDelivery{Token: tok, Delivered: delivered}
				if due == nil {
					tracker.applySingleFeedback(result, s.reg, nil, nil)
				} else {
					*due = append(*due, feedback{tracker, result})
				}
			})
			packets += k
			bytes += l
			d.StreamBytes += stream
		}
	}
	return packets, bytes
}
