package net

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stalledSink struct {
	stubReliableChannel
	frames chan byte
}

func (c *stalledSink) WriteBatch(ctx context.Context, frames [][]byte) error {
	for _, f := range frames {
		select {
		case c.frames <- f[0]:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestWriteGroupIsolationAndOrdering(t *testing.T) {
	var g writeGroup
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var sessions []*Session
	const n = 96
	for i := range n {
		s := newSession(int64(i), &stalledSink{frames: make(chan byte)}, nil, nil)
		sessions = append(sessions, s)
		wg.Add(1)
		go func() { defer wg.Done(); g.serve(ctx, s) }()
	}
	deadline := time.After(5 * time.Second)
	for {
		g.mu.Lock()
		ready := g.workers == n && g.active == 0
		if ready {
			g.limit = 2
		}
		g.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-deadline:
			t.Fatal("writers failed to park")
		case <-time.After(time.Millisecond):
		}
	}
	var b StreamWakes
	for j := range 5 {
		for _, s := range sessions {
			if err := b.SendSlabBatchPrevalidated(s, []byte{byte(j)}, []SlabFrame{{Len: 1}}, nil, false); err != nil {
				t.Fatal(err)
			}
		}
		b.Flush()
	}
	// The first writes cannot complete until all other sessions have written.
	// Even with a limit of two workers, slow consumers must not block their peers.
	for i := n - 1; i >= 0; i-- {
		s := sessions[i]
		for j := range 5 {
			select {
			case v := <-s.reliable.(*stalledSink).frames:
				if v != byte(j) {
					t.Fatalf("session %d: got %d want %d", i, v, j)
				}
			case <-deadline:
				t.Fatalf("session %d stalled behind a blocked peer", i)
			}
		}
		if i%2 == 0 {
			s.Close()
		}
	}
	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-deadline:
		t.Fatal("worker leak")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.workers != 0 || g.active != 0 || g.head != len(g.list) {
		t.Fatalf("left %d workers, %d active and %d pending", g.workers, g.active, len(g.list)-g.head)
	}
}

func TestIdleReliablePollAllocations(t *testing.T) {
	s := newSession(1, &captureReliableChannel{}, &captureDatagramChannel{}, nil)
	now := time.Now()
	if got := testing.AllocsPerRun(1000, func() {
		_, ok, _, err := s.nextReliablePacketForWrite(now, true, true, nil)
		if ok || err != nil {
			t.Fatalf("unexpected packet on empty lane: %v %v", ok, err)
		}
	}); got != 0 {
		t.Fatalf("empty poll allocated %v times", got)
	}
}

type countingSink struct {
	stubReliableChannel
	n atomic.Int64
}

func (c *countingSink) WriteBatch(_ context.Context, frames [][]byte) error {
	c.n.Add(int64(len(frames)))
	return nil
}

// Several simulations and event senders wake one group. No batch may stay in
// the inbox once every sender has returned.
func TestWriteGroupConcurrentWakes(t *testing.T) {
	var g writeGroup
	var writers, senders sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const n, rounds = 160, 300
	sessions := make([]*Session, n)
	for i := range sessions {
		sessions[i] = newSession(int64(i), &countingSink{}, nil, nil)
		writers.Go(func() { g.serve(ctx, sessions[i]) })
	}
	for i := range sessions {
		for sessions[i].writer.Load() == nil {
			time.Sleep(time.Millisecond)
		}
	}
	for part := range 4 {
		senders.Go(func() {
			own := sessions[part*n/4 : (part+1)*n/4]
			var b StreamWakes
			for round := range rounds {
				for _, s := range own {
					if err := b.SendSlabBatchPrevalidated(s, []byte{1}, []SlabFrame{{Len: 1}}, nil, false); err != nil {
						t.Error(err)
					}
				}
				b.Flush()
				own[round%len(own)].Send([]byte{2})
				for _, s := range own {
					for s.streamQ.len() > sendBufSize/2 {
						time.Sleep(10 * time.Microsecond)
					}
				}
			}
		})
	}
	senders.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var total int64
		for _, s := range sessions {
			total += s.reliable.(*countingSink).n.Load()
		}
		if total == n*rounds+4*rounds {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("delivered %d of %d", total, n*rounds+4*rounds)
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	writers.Wait()
	if g.incoming.Load() != nil || g.users.Load() != 0 {
		t.Fatal("group left work or users behind")
	}
}

func parkedSession(t *testing.T, ctx context.Context, g *writeGroup, sink reliableMessageChannel) *Session {
	t.Helper()
	s := newSession(1, sink, nil, nil)
	go g.serve(ctx, s)
	for deadline := time.Now().Add(5 * time.Second); s.writerState.Load() != writerIdle || s.writer.Load() == nil; {
		if time.Now().After(deadline) {
			t.Fatal("writer failed to park")
		}
		time.Sleep(time.Millisecond)
	}
	return s
}

func TestTickWakesHoldUntilEnd(t *testing.T) {
	var g writeGroup
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink := &countingSink{}
	s := parkedSession(t, ctx, &g, sink)
	arrived := func(n int64) bool {
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if sink.n.Load() == n {
				return true
			}
		}
		return false
	}
	var tick TickWakes
	s.queueStreamCopy([]byte{1}, &tick)
	if !arrived(1) {
		t.Fatal("an event outside the tick waited")
	}
	tick.Begin()
	s.queueStreamCopy([]byte{2}, &tick)
	s.Send([]byte{3}) // Joins the queue of an already claimed writer.
	time.Sleep(20 * time.Millisecond)
	if sink.n.Load() != 1 {
		t.Fatal("writer ran inside the tick")
	}
	tick.End()
	tick.End()
	if !arrived(3) {
		t.Fatal("tick end lost a wake")
	}
	s.queueStreamCopy([]byte{4}, nil)
	if !arrived(4) {
		t.Fatal("no immediate wake")
	}
}

// Moving writers need no help. A blocked one gets a single replacement.
func TestWriterRescueReplacesOnlyStalledWriters(t *testing.T) {
	g := writeGroup{
		limit: 4, active: 4, workers: 100, armed: true, busy: 4, fresh: 4,
		list: make([]*sessionWriter, 96), rescue: time.NewTimer(time.Hour),
	}
	g.ready.L = &g
	defer func() { g.rescue.Stop() }()
	g.unblock()
	if g.active != 4 || !g.armed || g.fresh != 0 {
		t.Fatal("woke parked writers during progress")
	}
	g.fresh = 3
	g.unblock()
	if g.active != 5 || !g.armed {
		t.Fatal("blocked writer was not replaced")
	}
	g.busy, g.fresh = 60, 0
	g.unblock()
	if g.active != 65 {
		t.Fatal("stalled writers were not replaced", g.active)
	}
}
