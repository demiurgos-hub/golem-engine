package net

import (
	"context"
	"log"
	"math/bits"
	"runtime"
	"sync"
	"time"
)

const (
	maxWriteShards          = 8
	writeGroupStallInterval = 4 * time.Millisecond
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
	completed              uint64
	lastCompleted          uint64
	rescue                 *time.Timer
	armed                  bool
	shard                  uint8
	_                      [64]byte // pad shards onto distinct cache lines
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
	shard      uint8
}

// serve contributes exactly one worker and retires it when any session ends.
// Publication precedes the initial drain, covering sends during OnConnect.
func (g *writeGroup) serve(ctx context.Context, s *Session) {
	w := &sessionWriter{group: g, session: s, ctx: ctx, shard: g.shard}
	s.writerState.Store(writerReady)
	w.cancelWake = context.AfterFunc(ctx, s.signalWake)
	g.mu.Lock()
	if g.ready.L == nil {
		g.ready.L = &g.mu
		if g.limit <= 0 {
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
		g.mu.Unlock()
		retired := job.drain()
		g.mu.Lock()
		g.completed++
		if retired {
			g.workers--
			g.active--
			wake := g.planWakeLocked()
			g.mu.Unlock()
			for ; wake > 0; wake-- {
				g.ready.Signal()
			}
			return
		}
	}
}

func (g *writeGroup) enqueue(jobs []*sessionWriter) {
	g.mu.Lock()
	if g.head > 0 && len(g.list)+len(jobs) > cap(g.list) {
		n := copy(g.list, g.list[g.head:])
		clear(g.list[n:])
		g.list = g.list[:n]
		g.head = 0
	}
	g.list = append(g.list, jobs...)
	wake := g.planWakeLocked()
	g.mu.Unlock()
	for ; wake > 0; wake-- {
		g.ready.Signal()
	}
}

func (g *writeGroup) planWakeLocked() int {
	n := len(g.list) - g.head
	if n == 0 {
		return 0
	}
	wake := min(n, min(g.limit, g.workers)-g.active)
	if wake < 0 {
		wake = 0
	}
	g.active += wake
	if g.active < g.workers && !g.armed {
		g.armed = true
		g.lastCompleted = g.completed
		if g.rescue == nil {
			g.rescue = time.AfterFunc(writeGroupStallInterval, g.unblock)
		} else {
			g.rescue.Reset(writeGroupStallInterval)
		}
	}
	return wake
}

func (g *writeGroup) unblock() {
	g.mu.Lock()
	g.armed = false
	pending := len(g.list) - g.head
	if pending <= 0 || g.active >= g.workers {
		g.mu.Unlock()
		return
	}
	wake := 0
	if g.completed == g.lastCompleted {
		// Active writers made zero progress during the rescue window; wake
		// additional workers incrementally so stalled transports cannot block peers.
		step := max(g.limit, g.active)
		if step < 1 {
			step = 1
		}
		wake = min(pending, step, g.workers-g.active)
		g.active += wake
	}
	if pending > wake && g.active < g.workers {
		g.armed = true
		g.lastCompleted = g.completed
		g.rescue.Reset(writeGroupStallInterval)
	}
	g.mu.Unlock()
	for ; wake > 0; wake-- {
		g.ready.Signal()
	}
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

type wakeShard struct {
	group *writeGroup
	jobs  [128]*sessionWriter
	n     int
}

// StreamWakes collects ready writers during one synchronous send loop.
// Its zero value is usable. Call Flush on all return paths.
type StreamWakes struct {
	shards [maxWriteShards]wakeShard
	used   uint8
}

// Add schedules s's writer in the batched wake set. Call Flush before returning.
func (b *StreamWakes) Add(s *Session) {
	b.add(s)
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
	idx := w.shard
	if idx >= maxWriteShards {
		idx = 0
	}
	sh := &b.shards[idx]
	if sh.n > 0 && sh.group != w.group {
		b.flushShard(idx)
	}
	sh.group = w.group
	sh.jobs[sh.n] = w
	sh.n++
	b.used |= 1 << idx
	if sh.n == len(sh.jobs) {
		b.flushShard(idx)
	}
}

func (b *StreamWakes) flushShard(idx uint8) {
	sh := &b.shards[idx]
	if sh.n == 0 {
		return
	}
	sh.group.enqueue(sh.jobs[:sh.n])
	clear(sh.jobs[:sh.n])
	sh.n = 0
	sh.group = nil
	b.used &^= 1 << idx
}

// Flush makes every collected session runnable and resets the batch.
func (b *StreamWakes) Flush() {
	for b.used != 0 {
		idx := uint8(bits.TrailingZeros8(b.used))
		b.flushShard(idx)
	}
}
