package golem

import "time"

// HandoffStats covers a sampling interval on one Worker. Durations are wall
// time. Entity completion is sampled on the source at settlement. Its latency
// includes queuing and retries, so it can overlap other transfers and ticks.
type HandoffStats struct {
	Completed           uint64
	Latency, MaxLatency time.Duration

	// Processing includes all destination work during a nonempty tick.
	Batches                   uint64
	Processing, MaxProcessing time.Duration
	// QueueTime is admission to suspension. TransitTime ends at claim.
	// Installation excludes remapping, arrival and completion callbacks.
	QueueTime, TransitTime, Installation, Restoration, Settlement, Callbacks time.Duration
	Installed, Restored, SessionMoves, Rejected, Recalled, Canceled          uint64
	Queued, InTransit, PeakPending                                           int
	Refused                                                                  uint64
}

// TakeHandoffStats returns and resets interval counters on the Worker tick.
// Call it from a single sampler, for example in OnTickEnd. It leaves the
// cumulative Stats counters and the main tick wall time unchanged.
func (w *Worker) TakeHandoffStats() HandoffStats {
	stats := w.handoffStats
	q := &w.arrivals
	stats.InTransit = int(q.detached.Load())
	stats.Queued = max(0, int(q.reserved.Load()+q.logins.Load())-stats.InTransit)
	stats.PeakPending = int(q.intervalPeak.Swap(int32(stats.Queued + stats.InTransit)))
	stats.Refused = q.intervalRefused.Swap(0)
	w.handoffStats = HandoffStats{}
	return stats
}

func (w *Worker) recordArrival(m *migration, claim time.Time, elapsed time.Duration, err error) {
	q, transit := m.suspended.Sub(m.started), claim.Sub(m.suspended)
	install := elapsed - m.callbacks
	h, c := &w.handoffStats, &w.counters
	h.QueueTime += q
	h.TransitTime += transit
	h.Installation += install
	h.Callbacks += m.callbacks
	c.queue.Add(int64(q))
	c.transit.Add(int64(transit))
	c.install.Add(int64(install))
	c.callbacks.Add(int64(m.callbacks))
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
