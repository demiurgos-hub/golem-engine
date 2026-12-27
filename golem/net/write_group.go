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
	// Senders leave ready sessions here instead of waiting for mu. Everyone
	// using mu counts in users. The last one out collects what is left.
	users    atomic.Int32
	incoming atomic.Pointer[wakeBatch]
}

const wakeBatchSize = 64

type wakeBatch struct {
	next *wakeBatch
	jobs [wakeBatchSize]*sessionWriter
	n    int
}

var wakeBatches = sync.Pool{New: func() any { return new(wakeBatch) }}

// Signalling a parked writer costs the sender. It wakes a few, and each
// writer that starts wakes more while work remains.
const wakeFanout = 2

// Lock and Unlock implement sync.Locker for the condition variable.
func (g *writeGroup) Lock() {
	g.users.Add(1)
	g.mu.Lock()
}

func (g *writeGroup) Unlock() {
	for {
		g.collectLocked()
		g.mu.Unlock()
		if g.users.Add(-1) != 0 || g.incoming.Load() == nil {
			return
		}
		g.Lock()
	}
}

func (g *writeGroup) collectLocked() {
	if g.incoming.Load() == nil {
		return
	}
	var first *wakeBatch
	for b := g.incoming.Swap(nil); b != nil; {
		b.next, first, b = first, b, b.next // restore arrival order
	}
	for b := first; b != nil; {
		g.appendLocked(b.jobs[:b.n])
		next := b.next
		clear(b.jobs[:b.n])
		b.next, b.n = nil, 0
		wakeBatches.Put(b)
		b = next
	}
	g.wakeLocked()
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
	g.Lock()
	if g.ready.L == nil {
		g.ready.L = g
		g.limit = max(2, runtime.GOMAXPROCS(0))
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
		if g.active < g.limit {
			g.wakeLocked()
		}
		g.Unlock()
		retired := job.drain()
		g.Lock()
		if retired {
			g.workers--
			g.active--
			g.wakeLocked()
			g.Unlock()
			return
		}
	}
}

// enqueue makes up to wakeBatchSize sessions runnable. A simulation calls it
// while writers contend for mu, so it hands the batch to a current user of the
// lock when there is one.
func (g *writeGroup) enqueue(jobs []*sessionWriter) {
	b := wakeBatches.Get().(*wakeBatch)
	b.n = copy(b.jobs[:], jobs)
	for {
		b.next = g.incoming.Load()
		if g.incoming.CompareAndSwap(b.next, b) {
			break
		}
	}
	if g.users.Load() == 0 {
		g.Lock()
		g.Unlock()
	}
}

func (g *writeGroup) appendLocked(jobs []*sessionWriter) {
	if g.head > 0 && len(g.list)+len(jobs) > cap(g.list) {
		n := copy(g.list, g.list[g.head:])
		clear(g.list[n:])
		g.list = g.list[:n]
		g.head = 0
	}
	g.list = append(g.list, jobs...)
}

func (g *writeGroup) wakeLocked() {
	n := len(g.list) - g.head
	if n == 0 {
		return
	}
	for i := min(n, min(g.limit, g.workers)-g.active, wakeFanout); i > 0; i-- {
		g.active++
		g.ready.Signal()
	}
	if g.active < g.workers && !g.armed {
		g.armed = true
		if g.rescue == nil {
			g.rescue = time.AfterFunc(time.Millisecond, g.unblock)
		} else {
			g.rescue.Reset(time.Millisecond)
		}
	}
}

func (g *writeGroup) unblock() {
	g.Lock()
	g.armed = false
	for i := min(len(g.list)-g.head, g.workers-g.active); i > 0; i-- {
		g.active++
		g.ready.Signal()
	}
	g.Unlock()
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

// StreamWakes collects ready writers during one synchronous send loop.
// Its zero value is usable. Call Flush on all return paths.
type StreamWakes struct {
	jobs [wakeBatchSize]*sessionWriter
	n    int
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
	if b.n > 0 && b.jobs[0].group != w.group {
		b.Flush()
	}
	b.jobs[b.n] = w
	b.n++
	if b.n == len(b.jobs) {
		b.Flush()
	}
}

// Flush makes every collected session runnable and resets the batch.
func (b *StreamWakes) Flush() {
	if b.n == 0 {
		return
	}
	b.jobs[0].group.enqueue(b.jobs[:b.n])
	clear(b.jobs[:b.n])
	b.n = 0
}
