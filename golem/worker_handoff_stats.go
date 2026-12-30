package golem

import "time"

// HandoffStats covers a sampling interval on one Worker. Durations are wall
// time. A transfer is counted on its source when it completes. Its latency
// includes queuing and retries, so it can overlap other transfers and ticks.
type HandoffStats struct {
	Completed           uint64
	Latency, MaxLatency time.Duration

	// Processing covers nonempty incoming batches, including failed attempts.
	// Ordinary offers run between ticks. Callback teleports are processed
	// inside the destination tick, including successful completion.
	Batches                   uint64
	Processing, MaxProcessing time.Duration

	// SlotWait covers contended waits for this Worker's own execution slot.
	SlotWaits             uint64
	SlotWait, MaxSlotWait time.Duration

	// PriorityWait covers bounded waits for a busy source, including session
	// moves. PriorityMisses counts waits that ended without acquiring the slot.
	// On-tick waits are also included in tick wall time.
	PriorityWaits, PriorityMisses uint64
	PriorityWait, MaxPriorityWait time.Duration
}

// TakeHandoffStats returns and resets interval counters on the Worker tick.
// Call it from a single sampler, for example in OnTickEnd. It leaves the
// cumulative Stats counters and the main tick wall time unchanged.
func (w *Worker) TakeHandoffStats() HandoffStats {
	stats := w.handoffStats
	w.handoffStats = HandoffStats{}
	return stats
}

func (w *Worker) lockExecutionSlot() {
	turn := w.pair.Load()
	if turn == nil && w.gate.TryLock() {
		return
	}
	start := time.Now()
	if turn != nil && turn.source == w {
		w.yieldToTransfer(turn)
	}
	w.gate.Lock()
	elapsed := time.Since(start)
	w.handoffStats.SlotWaits++
	w.handoffStats.SlotWait += elapsed
	w.handoffStats.MaxSlotWait = max(w.handoffStats.MaxSlotWait, elapsed)
}
