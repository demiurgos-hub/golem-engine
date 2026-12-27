package net

import (
	"context"
	"sync"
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

type pacedSink struct {
	stubReliableChannel
	gate <-chan struct{}
	done chan int64
	id   int64
}

func (c *pacedSink) WriteBatch(ctx context.Context, _ [][]byte) error {
	if c.gate != nil {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.done <- c.id
	return nil
}

func TestWriteGroupHealthyBurstNoThunderingHerd(t *testing.T) {
	var g writeGroup
	g.limit = 2
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const n = 40
	done := make(chan int64, n)
	gate := make(chan struct{})
	var sessions []*Session
	for i := range n {
		// First 4 sessions complete immediately; remaining sessions wait on gate
		// so we can deterministically invoke unblock after observed progress.
		var sessionGate <-chan struct{}
		if i >= 4 {
			sessionGate = gate
		}
		s := newSession(int64(i+1), &pacedSink{gate: sessionGate, done: done, id: int64(i + 1)}, nil, nil)
		sessions = append(sessions, s)
		wg.Add(1)
		go func() { defer wg.Done(); g.serve(ctx, s) }()
	}
	deadline := time.After(5 * time.Second)
	for {
		g.mu.Lock()
		ready := g.workers == n && g.active == 0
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
	for _, s := range sessions {
		if err := b.SendBatchOwnedPrevalidated(s, [][]byte{{1}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	b.Flush()
	// Wait until the first 4 sessions complete and g.completed advances past lastCompleted.
	received := 0
	for received < 4 {
		select {
		case <-done:
			received++
		case <-deadline:
			t.Fatalf("only %d/4 initial sessions drained", received)
		}
	}
	for {
		g.mu.Lock()
		progressed := g.completed > g.lastCompleted && len(g.list)-g.head > 0
		g.mu.Unlock()
		if progressed {
			break
		}
		select {
		case <-deadline:
			t.Fatal("writeGroup did not record completed progress")
		case <-time.After(time.Millisecond):
		}
	}
	// Invoking unblock after recorded progress must not wake extra workers.
	g.unblock()
	g.mu.Lock()
	activeAfterProgress := g.active
	g.mu.Unlock()
	if activeAfterProgress > g.limit {
		t.Fatalf("healthy burst woke %d active workers, want <= %d", activeAfterProgress, g.limit)
	}
	close(gate)
	for received < n {
		select {
		case <-done:
			received++
		case <-deadline:
			t.Fatalf("only %d/%d sessions drained", received, n)
		}
	}
	cancel()
	wg.Wait()
}
