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
	offset, step time.Duration
	sweep        uint64
}

type slotMiss struct {
	local, peer uint64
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
	s.misses[src.id] = slotMiss{w.tick, progress}
	if prev.local != 0 && prev.local+1 == w.tick && progress > prev.peer {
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
		// Different strides keep reciprocal moves from remaining in lockstep.
		// Bit reversal visits midpoints of successively smaller gaps.
		// Sample strides between 1/16 and 1/8 of a period.
		fraction := time.Duration(bits.Reverse16(uint16(id) + uint16(s.sweep)))
		s.step = interval/8 - (interval/16)*fraction/(1<<16)
		s.sweep++
		if s.offset == limit || (s.offset == 0 && id%2 == 0) {
			s.step = -s.step
		}
	}
	delta := min(limit, max(-limit, s.offset+s.step)) - s.offset
	s.offset += delta
	return interval + delta
}
