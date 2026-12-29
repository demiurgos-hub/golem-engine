package golem

import (
	"math/bits"
	"time"
)

// Only the destination loop touches its schedule. A busy peer is sampled
// once per local tick, even when several kinds of offer come from it.
type workerSchedule struct {
	misses       []slotMiss
	adjust       bool
	peer         WorkerID
	offset, step time.Duration
	sweep        uint64
}

type slotMiss struct {
	local, peer uint64
	through     uint64 // last consecutive attempt, including snapshot deferrals
}

// A split capture neither causes a timing shift nor breaks a run of busy
// attempts. Keep local separate so a session move can still sample this tick.
func (w *Worker) deferredSlot(src *Worker) {
	if w.schedule.misses == nil {
		return
	}
	prev := &w.schedule.misses[src.id]
	if prev.local != 0 && prev.through+1 == w.tick {
		prev.through = w.tick
	}
}

func (w *Worker) missedSlot(src *Worker) {
	s := &w.schedule
	if s.misses == nil {
		s.misses = make([]slotMiss, len(w.gateway.workers))
	}
	prev := s.misses[src.id]
	if prev.local == w.tick {
		return
	}
	progress := src.progress.tick.Load()
	s.misses[src.id] = slotMiss{local: w.tick, peer: progress, through: w.tick}
	if prev.local != 0 && prev.through+1 >= w.tick && progress > prev.peer {
		// Choose independently of the order of offers in the session map.
		if !s.adjust || src.id < s.peer {
			s.peer = src.id
		}
		s.adjust = true
	}
}

// Sweep a full period about the nominal phase, changing the sampling grid
// on each reversal so even a short idle window can eventually be sampled.
// Keep a successful phase and never accumulate drift against the wire clock.
func (s *workerSchedule) advance(id WorkerID, interval time.Duration) time.Duration {
	if !s.adjust {
		return interval
	}
	s.adjust = false
	limit := interval / 2
	if s.step == 0 || s.offset == limit || s.offset == -limit {
		// Reciprocal destinations start in opposite directions. Give the
		// lower site the faster stride so they also separate when an earlier
		// transfer or a reversal left both sweeping in the same direction.
		fraction := time.Duration(bits.Reverse16(uint16(id) + uint16(s.sweep)))
		s.step = interval/8 - (interval/64)*fraction/(1<<16)
		if id > s.peer {
			s.step -= interval / 32
		}
		s.sweep++
		if s.offset == limit || (s.offset == 0 && id < s.peer) {
			s.step = -s.step
		}
	}
	delta := min(limit, max(-limit, s.offset+s.step)) - s.offset
	s.offset += delta
	return interval + delta
}
