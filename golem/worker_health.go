package golem

import (
	"sync/atomic"
	"time"
)

// All ages use the same monotonic time base, including before the first tick.
var healthOrigin = time.Now()

type workerProgress struct {
	started atomic.Int64
	tick    atomic.Uint64
	elapsed [2]atomic.Int64
}

func (p *workerProgress) record(tick uint64) {
	// Publish after the end hooks. The previous slot remains readable even
	// when the scheduler preempts the writer between the two stores.
	p.elapsed[tick%2].Store(time.Since(healthOrigin).Nanoseconds())
	p.tick.Store(tick)
}

func (p *workerProgress) last() (uint64, time.Time) {
	for {
		tick := p.tick.Load()
		if tick == 0 {
			return 0, time.Time{}
		}
		elapsed := p.elapsed[tick%2].Load()
		if p.tick.Load() == tick {
			return tick, healthOrigin.Add(time.Duration(elapsed))
		}
	}
}

// LastTickCompleted returns the end time of the latest successful tick including
// OnTickEnd, or zero before the first completion. Safe from any goroutine.
func (w *Worker) LastTickCompleted() time.Time {
	_, last := w.progress.last()
	return last
}

// WorkerHealth describes one independent simulation loop. Elapsed is measured
// from loop startup until the first tick finishes, then from the last completion.
type WorkerHealth struct {
	ID                WorkerID
	Tick              uint64
	LastTickCompleted time.Time
	Elapsed           time.Duration
	Stalled           bool
	ActiveMigration   uint64
}

// WorkerHealth samples every Worker in site order without acquiring simulation
// locks. A nonpositive timeout disables stall classification. Restart a
// server if a Worker remains stalled. Claimed moves cannot be reclaimed.
func (s *Server) WorkerHealth(timeout time.Duration) []WorkerHealth {
	ws := s.gateway.workers
	out := make([]WorkerHealth, len(ws))
	for i, w := range ws {
		tick, last := w.progress.last()
		h := WorkerHealth{ActiveMigration: w.arrivals.current.Load(), ID: w.id, Tick: tick, LastTickCompleted: last}
		if tick != 0 {
			h.Elapsed = time.Since(last)
		} else if start := w.progress.started.Load(); start != 0 {
			h.Elapsed = time.Since(healthOrigin) - time.Duration(start)
		}
		h.Stalled = timeout > 0 && h.Elapsed >= timeout
		out[i] = h
	}
	return out
}
