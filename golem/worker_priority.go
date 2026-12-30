package golem

import (
	"math/bits"
	"sync/atomic"
	"time"
)

// A one-place channel passes the slot directly to a queued waiter. Even an
// overdue Worker must release it before starting another tick. A timeout
// leaves no goroutine behind to acquire the slot later.
type executionSlot chan struct{}

func (s executionSlot) Lock()   { s <- struct{}{} }
func (s executionSlot) Unlock() { <-s }
func (s executionSlot) TryLock() bool {
	select {
	case s <- struct{}{}:
		return true
	default:
		return false
	}
}

// Only the current destination touches this state. Count distinct local ticks,
// not the number of offers, between-tick polls or messages in a batch.
type transferRetry struct {
	destination WorkerID
	last        uint64
	misses      uint8
	progress    uint64
}

type transferTurn struct {
	source  *Worker
	done    chan struct{}
	granted atomic.Bool
}

// Keep the reservation until the end of the destination's incoming batch.
// The source can resume after a short grace period even if a completion
// callback stalls. It must not join another pair during the actual wait.
func (w *Worker) yieldToTransfer(turn *transferTurn) {
	timer := time.NewTimer(time.Millisecond)
	defer timer.Stop()
	select {
	case <-turn.done:
	case <-timer.C:
	case <-w.schedule.stop:
	}
	if turn.granted.Load() {
		w.pair.CompareAndSwap(turn, nil)
	}
}

// Track timeouts per pair so a batch cannot keep waiting on a stalled peer.
type transferTimeout struct {
	progress, local uint64
	phase           uint16
}

func (w *Worker) retryLimit(src *Worker, progress uint64) time.Duration {
	limit := min(2*time.Second/time.Duration(w.config.TickRate), 100*time.Millisecond)
	if w.schedule.timeouts == nil || w.schedule.timeouts[src.id].progress == 0 {
		return limit
	}
	t := &w.schedule.timeouts[src.id]
	if t.progress == progress || t.local == w.tick {
		return 0
	}
	// If another local tick will probably fit before the next release,
	// do useful work first. This estimate only affects the wait after a
	// timeout. Every attempt still tries the slot immediately.
	remaining := src.TickStats().LastDuration - time.Since(src.LastTickCompleted())
	if remaining < limit {
		return limit
	}
	t.local = w.tick
	if remaining > w.TickStats().LastDuration {
		return 0
	}
	// Both ticks can be longer than the wait limit. Equal waits can then
	// repeat the same overlap forever. Use opposite halves of the range
	// for reciprocal offers, swapping halves after 1, 2, 4, ... attempts
	// so unequal tick lengths can also move out of phase.
	t.phase++
	fraction := time.Duration(bits.Reverse16(t.phase+uint16(w.id))) / 2
	longer := w.id < src.id
	if bits.Len16(t.phase)%2 == 0 {
		longer = !longer
	}
	if longer {
		fraction += 1 << 15
	}
	return max(time.Nanosecond, limit*fraction/(1<<16))
}

func (w *Worker) finishTransferTurn() {
	if turn := w.pair.Load(); turn != nil && turn.source != w {
		w.pair.Store(nil)
		turn.source.pair.CompareAndSwap(turn, nil)
		close(turn.done)
	}
}

func (r *transferRetry) ready(w *Worker, progress uint64) bool {
	if r.misses == 0 || r.destination != w.id {
		*r = transferRetry{destination: w.id, last: w.tick, misses: 1, progress: progress}
		return false
	}
	if r.last == w.tick {
		return false
	}
	r.last = w.tick
	if r.misses < 2 {
		r.misses++
		return false
	}
	return progress > r.progress
}

// waitForTransfer follows a failed TryLock. One wait per local tick is
// shared by all kinds of transfer, even if a large batch loses its source.
// Success returns with both slots held for the normal validation and commit.
func (w *Worker) waitForTransfer(src *Worker, r *transferRetry) bool {
	s := &w.schedule
	progress := src.progress.tick.Load()
	if s.stop == nil || !r.ready(w, progress) || s.waited == w.tick {
		return false
	}
	limit := w.retryLimit(src, progress)
	if limit == 0 {
		return false
	}
	// Reserve both endpoints in site order. Busy pairs keep trying without
	// blocking, so reciprocal transfers and longer cycles cannot form wait chains.
	a, b := w, src
	if a.id > b.id {
		a, b = b, a
	}
	if a.pair.Load() != nil || b.pair.Load() != nil {
		return false
	}
	turn := &transferTurn{source: src, done: make(chan struct{})}
	if !a.pair.CompareAndSwap(nil, turn) {
		return false
	}
	if !b.pair.CompareAndSwap(nil, turn) {
		a.pair.CompareAndSwap(turn, nil)
		close(turn.done)
		return false
	}

	s.waited = w.tick
	r.progress = progress
	start := time.Now()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	acquired := false
	select {
	case src.gate <- struct{}{}:
		turn.granted.Store(true)
		select {
		case <-s.stop:
			src.gate.Unlock()
		default:
			acquired = true
		}
	case <-s.stop:
	case <-timer.C:
	}
	elapsed := time.Since(start)
	stats := &w.handoffStats
	stats.PriorityWaits++
	stats.PriorityWait += elapsed
	stats.MaxPriorityWait = max(stats.MaxPriorityWait, elapsed)
	if !acquired {
		stats.PriorityMisses++
		if s.timeouts == nil {
			s.timeouts = make([]transferTimeout, len(w.gateway.workers))
		}
		s.timeouts[src.id].progress = progress
		w.finishTransferTurn()
	} else if s.timeouts != nil {
		s.timeouts[src.id] = transferTimeout{}
	}
	return acquired
}
