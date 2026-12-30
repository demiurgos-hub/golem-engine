package golem

import (
	"math/bits"
	"time"
)

// Only the destination loop touches its schedule. A busy peer is sampled
// once per local tick, even when several kinds of offer come from it.
type workerSchedule struct {
	stop         <-chan struct{}
	waited       uint64
	priority     destinationPriority
	timeouts     []transferTimeout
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

// Sweep a full period about the nominal phase. Use each stride in both
// directions: otherwise the high bit of the reversed counter always picks
// the same half of the stride range for each direction, leaving gaps.
// Keep a successful phase and never accumulate drift against the wire clock.
func (s *workerSchedule) advance(id WorkerID, interval time.Duration, deadline time.Time) time.Duration {
	if !s.adjust {
		return interval
	}
	s.adjust = false
	limit := interval / 2
	if s.step == 0 || s.offset == limit || s.offset == -limit {
		// Reciprocal destinations start in opposite directions. Give the
		// lower site the faster stride so they also separate when an earlier
		// transfer or a reversal left both sweeping in the same direction.
		fraction := time.Duration(bits.Reverse16(uint16(id) + uint16(s.sweep/2)))
		s.step = interval/8 - (interval/32)*fraction/(1<<16)
		if id > s.peer {
			s.step -= interval / 32
		}
		s.sweep++
		if s.offset == limit || (s.offset == 0 && id < s.peer) {
			s.step = -s.step
		}
	}
	step := s.step
	if step < 0 {
		// Moving a busy destination's deadline into the past can consume
		// its own idle window on every retry. Scale the stride to use at
		// most 7/8 of the time left. An overdue tick has no time to
		// spare, even if the work itself took less than one period.
		if left := max(0, interval-time.Since(deadline)); left <= interval/7 {
			step = step * (7 * left) / interval
		}
	}
	delta := min(limit, max(-limit, s.offset+step)) - s.offset
	s.offset += delta
	return interval + delta
}
