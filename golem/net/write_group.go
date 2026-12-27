package net

import (
	"context"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Each live connection contributes a worker. Workers share ready sessions so
// a replication tick can wake a handful of writers once for the whole burst.
// No worker owns a connection while idle. The scheduler never holds its lock
// during transport I/O. If ready work stalls behind blocked transports, all
// pending sessions can run independently, just as with dedicated pumps.
type writeGroup struct {
	mu                     sync.Mutex
	ready                  sync.Cond
	workers, active, limit int
	list                   []*sessionWriter
	head                   int
	rescue                 *time.Timer
	armed                  bool
	epoch                  uint64
	busy, fresh            int // in I/O, and those that started since the last check
	incoming               atomic.Pointer[writerBatch]
	index                  int
	_                      [64]byte // avoid sharing a cache line with the next group
}

const maxWriterGroups = 8

// Each group drains a disjoint set of sessions. Leave scheduling headroom
// for the simulation and read pumps, and distribute the remaining budget.
func newWriteGroups() []writeGroup {
	procs := runtime.GOMAXPROCS(0)
	budget := max(2, procs-procs/4)
	groups := make([]writeGroup, min(maxWriterGroups, budget))
	for i := range groups {
		groups[i].index = i
		groups[i].limit = (budget + len(groups) - 1 - i) / len(groups)
	}
	return groups
}

const (
	writerIdle = iota
	writerReady
	writerRunning
	writerStopped
)

type sessionWriter struct {
	group      *writeGroup
	session    *Session
	ctx        context.Context
	cancelWake func() bool
	timer      *time.Timer
}

// serve contributes exactly one worker and retires it when any session ends.
// Publication precedes the initial drain, covering sends during OnConnect.
func (g *writeGroup) serve(ctx context.Context, s *Session) {
	w := &sessionWriter{group: g, session: s, ctx: ctx}
	s.writerState.Store(writerReady)
	w.cancelWake = context.AfterFunc(ctx, s.signalWake)
	g.mu.Lock()
	if g.ready.L == nil {
		g.ready.L = g
		if g.limit == 0 {
			g.limit = max(2, runtime.GOMAXPROCS(0))
		}
	}
	g.workers++
	g.active++
	s.writer.Store(w)
	g.list = append(g.list, w)
	for {
		for g.head == len(g.list) {
			g.active--
			g.ready.Wait()
		}
		job := g.list[g.head]
		g.list[g.head] = nil
		g.head++
		if g.head == len(g.list) {
			g.head = 0
			g.list = g.list[:0]
			if g.armed {
				g.rescue.Stop()
				g.armed = false
			}
		}
		epoch := g.epoch
		g.busy++
		g.fresh++
		g.Unlock()
		retired := job.drain()
		g.mu.Lock()
		g.busy--
		if epoch == g.epoch {
			g.fresh--
		}
		if retired {
			g.workers--
			g.active--
			g.wakeLocked()
			g.Unlock()
			return
		}
	}
}

type writerBatch struct {
	next *writerBatch
	jobs []*sessionWriter
}

var writerBatches = sync.Pool{New: func() any { return new(writerBatch) }}

// Lock and Unlock implement sync.Locker for ready, including the unlock
// inside Cond.Wait when the last active writer parks.
func (g *writeGroup) Lock() { g.mu.Lock() }

// Unlock releases the scheduling lock and collects any racing notifications.
func (g *writeGroup) Unlock() {
	g.mu.Unlock()
	// A producer publishes before trying the mutex again. Checking after
	// unlock closes the race with a producer that found it still held.
	if g.incoming.Load() != nil {
		g.collect()
	}
}

func (g *writeGroup) collect() {
	for g.mu.TryLock() {
		var fifo *writerBatch
		for b := g.incoming.Swap(nil); b != nil; {
			b.next, fifo, b = fifo, b, b.next
		}
		for fifo != nil {
			b := fifo
			fifo = b.next
			g.appendLocked(b.jobs)
			clear(b.jobs)
			b.jobs, b.next = b.jobs[:0], nil
			writerBatches.Put(b)
		}
		g.mu.Unlock()
		if g.incoming.Load() == nil {
			return
		}
	}
}

func (g *writeGroup) enqueue(jobs []*sessionWriter) {
	if g.mu.TryLock() {
		g.appendLocked(jobs)
		g.Unlock()
		return
	}
	// The stream data and ownership are already in each session's FIFO.
	// Only the ready notifications move here. At most one per live writer
	// can be outstanding, even if a transport stops draining entirely.
	b := writerBatches.Get().(*writerBatch)
	b.jobs = append(b.jobs[:0], jobs...)
	for {
		b.next = g.incoming.Load()
		if g.incoming.CompareAndSwap(b.next, b) {
			break
		}
	}
	g.collect()
}

func (g *writeGroup) appendLocked(jobs []*sessionWriter) {
	if g.head > 0 && len(g.list)+len(jobs) > cap(g.list) {
		n := copy(g.list, g.list[g.head:])
		clear(g.list[n:])
		g.list = g.list[:n]
		g.head = 0
	}
	g.list = append(g.list, jobs...)
	g.wakeLocked()
}

func (g *writeGroup) wakeLocked() {
	n := len(g.list) - g.head
	if n == 0 {
		return
	}
	for i := min(n, min(g.limit, g.workers)-g.active); i > 0; i-- {
		g.active++
		g.ready.Signal()
	}
	g.armLocked()
}

func (g *writeGroup) armLocked() {
	if g.active < g.workers && !g.armed {
		g.armed = true
		g.epoch++
		g.fresh = 0
		if g.rescue == nil {
			g.rescue = time.AfterFunc(time.Millisecond, g.unblock)
		} else {
			g.rescue.Reset(time.Millisecond)
		}
	}
}

func (g *writeGroup) unblock() {
	g.mu.Lock()
	if !g.armed {
		g.Unlock()
		return
	}
	g.armed = false
	for range g.replacementsLocked() {
		g.active++
		g.ready.Signal()
	}
	if len(g.list) != g.head {
		g.armLocked()
	}
	g.Unlock()
}

func (g *writeGroup) replacementsLocked() int {
	// Replace only writers still draining the very same session after a
	// whole interval. Double capacity if every active writer is blocked.
	pending := len(g.list) - g.head
	blocked := g.busy - g.fresh
	replace := blocked
	if blocked < g.active {
		replace = min(replace, g.limit-(g.active-blocked))
	}
	return max(0, min(pending, g.workers-g.active, replace))
}

// claimWriter makes the sender responsible for scheduling an idle writer. When
// racing the last drain, the running writer takes care of rescheduling.
func (s *Session) claimWriter() bool {
	for {
		v := s.writerState.Load()
		if v == writerReady || v == writerStopped {
			return false
		}
		if s.writerState.CompareAndSwap(v, writerReady) {
			return v == writerIdle
		}
	}
}

func (w *sessionWriter) drain() bool {
	s := w.session
	s.writerState.Store(writerRunning)
	if !s.isClosing() && w.ctx.Err() == nil {
		at, ok, now, err := s.drainOutboundWithWake(w.ctx)
		if err != nil {
			if !s.isExpectedSessionCloseError(err) {
				log.Printf("golem/net: session %d write pump closing reason=%s remote=%q transport=%q error=%v", s.ID, classifySessionError(err), s.RemoteAddr, s.TransportKind(), err)
			}
		} else {
			if ok {
				if d := at.Sub(now); d <= 0 {
					s.writerState.Store(writerReady)
				} else if w.timer == nil {
					w.timer = time.AfterFunc(d, s.signalWake)
				} else {
					w.timer.Reset(d)
				}
			} else if w.timer != nil {
				w.timer.Stop()
			}
			if !s.writerState.CompareAndSwap(writerRunning, writerIdle) {
				w.group.enqueue([]*sessionWriter{w})
			}
			return false
		}
	}
	s.writerState.Store(writerStopped)
	if w.timer != nil {
		w.timer.Stop()
	}
	w.cancelWake()
	s.closeNow()
	return true
}

type groupedWakes struct {
	group   *writeGroup
	jobs    [64]*sessionWriter
	n       int
	pending []*sessionWriter
}

// StreamWakes collects ready writers during one synchronous send loop.
// Its zero value is usable. Call Flush on all return paths.
type StreamWakes struct {
	// UntilFlush collects one simulation pass in reusable storage. Enable
	// only with a bounded number of recipients, before the first send.
	UntilFlush bool
	groups     [maxWriterGroups]groupedWakes
}

func (b *StreamWakes) add(s *Session) {
	w := s.writer.Load()
	if w == nil || b == nil {
		s.signalWake()
		return
	}
	if !s.claimWriter() {
		return
	}
	sh := &b.groups[w.group.index]
	if sh.group != w.group {
		sh.flush()
		sh.group = w.group
	}
	if b.UntilFlush {
		sh.pending = append(sh.pending, w)
		return
	}
	sh.jobs[sh.n] = w
	sh.n++
	if sh.n == len(sh.jobs) {
		sh.flush()
	}
}

func (sh *groupedWakes) flush() {
	if len(sh.pending) != 0 {
		sh.group.enqueue(sh.pending)
		clear(sh.pending)
		sh.pending = sh.pending[:0]
	}
	if sh.n > 0 {
		sh.group.enqueue(sh.jobs[:sh.n])
		clear(sh.jobs[:sh.n])
		sh.n = 0
	}
	sh.group = nil
}

// Flush makes every collected session runnable and resets the batch.
func (b *StreamWakes) Flush() {
	for i := range b.groups {
		b.groups[i].flush()
	}
}
