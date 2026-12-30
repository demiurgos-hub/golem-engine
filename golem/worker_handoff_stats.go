package golem

import "time"

// HandoffStats covers a sampling interval on one Worker. Durations are wall
// time. Entity completion is credited to the source at landing. Its latency
// includes queuing and retries, so it can overlap other transfers and ticks.
type HandoffStats struct {
	Completed           uint64
	Latency, MaxLatency time.Duration

	// Processing includes all destination work during a nonempty tick.
	Batches                   uint64
	Processing, MaxProcessing time.Duration
	// QueueTime is admission to suspension. TransitTime ends at claim.
	// Installation and Restoration exclude gameplay callbacks. Rejected
	// counts failed entity handoffs, Recalled counts withdrawn offers and
	// Refused counts admission capacity failures on this destination.
	QueueTime, TransitTime, Installation, Restoration, Settlement, Callbacks time.Duration
	Installed, Restored, SessionMoves, Rejected, Recalled, Canceled          uint64
	Queued, InTransit, PeakPending                                           int
	Refused                                                                  uint64
}

// TakeHandoffStats returns and resets interval counters on the Worker tick.
// Call it from a single sampler, for example in OnTickEnd. It leaves the
// cumulative Stats counters and the main tick wall time unchanged.
func (w *Worker) TakeHandoffStats() HandoffStats {
	q := &w.arrivals
	q.mu.Lock()
	stats := w.handoffStats
	w.handoffStats = HandoffStats{}
	q.mu.Unlock()
	stats.Queued, stats.InTransit = q.depth()
	stats.PeakPending = int(q.intervalPeak.Swap(int32(stats.Queued + stats.InTransit)))
	stats.Refused = q.intervalRefused.Swap(0)
	return stats
}

func (w *Worker) recordArrival(m *migration, claim time.Time, elapsed time.Duration, err error) {
	q, transit := m.suspended.Sub(m.started), claim.Sub(m.suspended)
	install := elapsed - m.callbacks
	h, c := &w.handoffStats, &w.counters
	h.QueueTime += q
	h.TransitTime += transit
	h.Installation += install
	w.recordCallbacks(m.callbacks)
	c.queue.Add(int64(q))
	c.transit.Add(int64(transit))
	c.install.Add(int64(install))

	if err == nil {
		h.Installed++
		if m.login != nil {
			h.SessionMoves++
			c.moved.Add(1)
		}
	}
	if w.observeMigration != nil {
		w.observeMigration(m, transit, install)
	}
}

func (q *migrationQueue) depth() (queued, transit int) {
	depth := int(q.reserved.Load() + q.logins.Load())
	transit = int(q.detached.Load())
	return max(0, depth-transit), transit
}

func (w *Worker) recordCallbacks(d time.Duration) {
	w.handoffStats.Callbacks += d
	w.counters.callbacks.Add(int64(d))
}

func (w *Worker) recordRecall() {
	w.counters.recalled.Add(1)
	w.handoffStats.Recalled++
}

func (w *Worker) recordCancellation() {
	w.counters.canceled.Add(1)
	w.handoffStats.Canceled++
}

// The destination credits the original source before delivering success.
// Serialize only these three interval fields with sampling and other
// landings, using the existing queue metadata lock.
func (w *Worker) recordCompletion(d time.Duration) {
	w.arrivals.mu.Lock()
	defer w.arrivals.mu.Unlock()
	h, c := &w.handoffStats, &w.counters
	h.Completed++
	h.Latency += d
	h.MaxLatency = max(h.MaxLatency, d)
	c.transfers.Add(1)
	c.latency.Store(int64(d))
	if int64(d) > c.longest.Load() {
		c.longest.Store(int64(d))
	}
}
