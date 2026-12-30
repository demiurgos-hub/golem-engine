// Compiled into golem only by the generated-entity benchmark overlay.
package golem

import golemnet "github.com/demiurgos-hub/golem-engine/golem/net"

// MovementBenchDriver holds four sessions and deterministic feedback counters.
type MovementBenchDriver struct {
	server *Server
	peers  [4]*Session
	loss   bool
	sent   uint64
}

// NewMovementBenchDriver attaches peers to the first four generated entities.
func NewMovementBenchDriver(s *Server, timed, mixed bool) *MovementBenchDriver {
	d := &MovementBenchDriver{server: s, loss: mixed}
	for i := range d.peers {
		sid := int64(i + 1)
		d.peers[i] = s.listener.MovementBenchPeer(sid, timed && (!mixed || i%2 == 0))
		s.AssignFOI(sid, int64(65536+i), 16, 2)
	}
	return d
}

// Report advances a full reporting period including quiet simulation steps.
func (d *MovementBenchDriver) Report(hz int, move func()) (int, int) {
	s := d.server
	packets, bytes := 0, 0
	for step := range 60 / hz {
		s.tick++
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
			k, l := peer.MovementBenchDrain(func(tok uint64) {
				d.sent++
				delivered := !d.loss || d.sent%100 != 0
				tracker.applySingleFeedback(golemnet.EventualStateDelivery{Token: tok, Delivered: delivered}, s.reg, nil, nil)
			})
			packets += k
			bytes += l
		}
	}
	return packets, bytes
}
