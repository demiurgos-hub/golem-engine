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
	t.Run("default", func(t *testing.T) { testWriteGroup(t, false) })
	t.Run("deferred", func(t *testing.T) { testWriteGroup(t, true) })
}

func testWriteGroup(t *testing.T, deferred bool) {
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
		g.Unlock()
		if ready {
			break
		}
		select {
		case <-deadline:
			t.Fatal("writers failed to park")
		case <-time.After(time.Millisecond):
		}
	}
	b := StreamWakes{UntilFlush: deferred}
	for j := range 5 {
		for i, s := range sessions {
			var err error
			if deferred && i%2 == 1 {
				err = b.SendBatchOwnedPrevalidated(s, [][]byte{{byte(j)}}, nil)
			} else {
				err = b.SendSlabBatchPrevalidated(s, []byte{byte(j)}, []SlabFrame{{Len: 1}}, nil, false)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if j == 0 && deferred && len(b.groups[0].pending) != n {
			t.Fatalf("queued %d writers before Flush, want %d", len(b.groups[0].pending), n)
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

func TestWriterRescueReplacesOnlyBlockedTransports(t *testing.T) {
	g := writeGroup{
		limit: 4, active: 4, workers: 100, armed: true,
		list: make([]*sessionWriter, 96), busy: 4, fresh: 4,
	}
	for _, tc := range []struct{ active, busy, fresh, expect int }{
		{4, 4, 4, 4},     // ordinary burst
		{4, 4, 3, 5},     // one stuck writer
		{5, 5, 4, 5},     // its replacement is making progress
		{5, 5, 0, 10},    // all stuck
		{64, 64, 0, 100}, // at most one worker per connection
	} {
		g.active, g.busy, g.fresh = tc.active, tc.busy, tc.fresh
		if got := tc.active + g.replacementsLocked(); got != tc.expect {
			t.Fatalf("busy %d, fresh %d: woke %d, want %d", tc.busy, tc.fresh, got, tc.expect)
		}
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

func TestWriterNotificationsDuringContention(t *testing.T) {
	var g writeGroup
	g.ready.L = &g
	g.Lock()
	// Make both sends collide with a writer holding the scheduler lock.
	// Reuse the producer's memory as StreamWakes.Flush does.
	const n = 2049
	input := make([]*sessionWriter, n)
	want := make([]*sessionWriter, n)
	for i := range input {
		input[i] = &sessionWriter{}
	}
	copy(want, input)
	done := make(chan struct{})
	go func() {
		g.enqueue(input[:n-1])
		g.enqueue(input[n-1:])
		clear(input)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		g.Unlock()
		t.Fatal("sender waited for the writer lock")
	}
	g.Unlock()
	if g.incoming.Load() != nil || len(g.list) != n {
		t.Fatalf("lost writer notifications, collected %d", len(g.list))
	}
	for i, w := range g.list {
		if w != want[i] {
			t.Fatalf("writer %d missing or reordered", i)
		}
	}
}

func TestStreamWakesRoutesEachGroup(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		groups := newWriteGroups()
		b := StreamWakes{UntilFlush: deferred}
		const n = 257
		for i := range n {
			for j := range groups {
				s := &Session{ID: int64(i)}
				s.writer.Store(&sessionWriter{group: &groups[j], session: s})
				b.add(s)
			}
		}
		b.Flush()
		b.Flush()
		for j := range groups {
			g := &groups[j]
			if len(g.list) != n || g.limit < 1 {
				t.Fatalf("group %d has %d jobs, limit %d", j, len(g.list), g.limit)
			}
			for i, w := range g.list {
				if w.group != g || w.session.ID != int64(i) {
					t.Fatalf("group %d, index %d: misrouted writer", j, i)
				}
			}
		}
	}
}

func TestStreamEventWakeRespectsDatagramProgress(t *testing.T) {
	l := NewListener(nil, Config{})
	for _, datagrams := range []bool{false, true} {
		var d datagramChannel
		if datagrams {
			d = &captureDatagramChannel{}
		}
		s := newSession(1, &captureReliableChannel{}, d, nil)
		l.sessions[1] = s
		g := &writeGroup{}
		s.writer.Store(&sessionWriter{group: g, session: s})
		var batch StreamWakes
		if err := batch.SendStreamServerEvent(l, 1, []byte{42}); err != nil {
			t.Fatal(err)
		}
		if (len(g.list) != 0) != datagrams || s.streamQ.len() != 1 {
			t.Fatalf("datagrams=%v: %d scheduled, %d events", datagrams, len(g.list), s.streamQ.len())
		}
		if err := batch.SendStreamServerEvent(l, 1, []byte{43}); err != nil {
			t.Fatal(err)
		}
		batch.Flush()
		if len(g.list) != 1 || s.streamQ.len() != 2 {
			t.Fatal("duplicate wake or lost event")
		}
	}
}
