package golem

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestWorkerMessagesOrdinary(t *testing.T) {
	s := NewServer(ServerConfig{})
	s.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
	w := s.Worker()
	driveWorker(t, w)
	if s.WorkerMessagingStats() != (WorkerMessagingStats{}) || w.messages.Load() != nil {
		t.Fatal("idle ordinary server allocated an inbox")
	}
	e := person(1, 0)
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	var got []int
	var handle func(*Worker, Entity, int)
	handle = func(dst *Worker, target Entity, n int) {
		if dst != w || dst.ID() != 0 || target != e || e.ticks != len(got) {
			t.Fatal("wrong receiver or tick phase")
		}
		got = append(got, n)
		if n == 1 {
			if err := SendRequest(w, 1, 2, handle); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := SendRequest(w, 1, 1, handle); err != nil || len(got) != 0 {
		t.Fatal(err, got)
	}
	driveWorker(t, w)
	if !slices.Equal(got, []int{1}) {
		t.Fatal("recursive send ran in same drain", got)
	}
	driveWorker(t, w)
	if !slices.Equal(got, []int{1, 2}) {
		t.Fatal(got)
	}
	if err := SendRequest(w, 1, 3, handle); err != nil {
		t.Fatal(err)
	}
	s.DeleteEntity(1)
	if err := SendRequest(w, 1, 4, handle); !errors.Is(err, ErrAuthority) {
		t.Fatal("missing entity", err)
	}
	// Reusing even the exact same object must invalidate old requests.
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	if err := SendRequest(w, 1, 5, nil); !errors.Is(err, ErrWorkerCommandHandler) {
		t.Fatal("missing handler", err)
	}
	driveWorker(t, w)
	want := WorkerMessagingStats{Accepted: 3, Executed: 2, Rejected: 2, Expired: 1}
	if len(got) != 2 || s.WorkerMessagingStats() != want {
		t.Fatal(got, s.WorkerMessagingStats())
	}
}

func moveMessageEntity(t *testing.T, src, dst *Worker, id int64, x float32) {
	t.Helper()
	done := src.Teleport(id, TeleportTarget{Position: p.Vec3{X: x}})
	select {
	case h := <-dst.transfers:
		dst.pending[h] = true
		dst.acceptPending()
	default:
		t.Fatal("missing transfer")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("transfer did not finish")
	}
}

func TestWorkerMessagesFIFOAcrossHandoffs(t *testing.T) {
	workers := testWorkers(t)
	a, b, c := workers[0], workers[1], workers[2]
	e := person(1, -100)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	var got []int
	send := func(n int) {
		if err := SendRequest(b, 1, n, func(w *Worker, target Entity, x int) {
			if w != c || target != e {
				t.Fatal("wrong authority")
			}
			got = append(got, x)
		}); err != nil {
			t.Fatal(err)
		}
	}
	send(1)
	c.OnArrival(func(Entity, WorkerID) { send(2) })
	moveMessageEntity(t, a, c, 1, 100)
	send(3)
	a.OnArrival(func(Entity, WorkerID) { send(4) })
	moveMessageEntity(t, c, a, 1, -100)
	send(5)
	c.OnArrival(func(Entity, WorkerID) { send(6) })
	moveMessageEntity(t, a, c, 1, 100)
	if len(got) != 0 {
		t.Fatal("gameplay during handoff")
	}
	driveWorker(t, c) // no old-owner tick required
	driveWorker(t, b)
	driveWorker(t, a)
	driveWorker(t, c)
	if !slices.Equal(got, []int{1, 2, 3, 4, 5, 6}) {
		t.Fatal(got)
	}
	want := WorkerMessagingStats{Accepted: 6, Executed: 6, Forwarded: 1 + 3 + 5}
	if stats := a.gateway.root.WorkerMessagingStats(); stats != want || b.WorkerMessagingStats().Accepted != 6 || c.WorkerMessagingStats().Executed != 6 {
		t.Fatal(stats)
	}
}

func TestWorkerMessagesSaturatedHandoff(t *testing.T) {
	workers := testWorkers(t)
	a, b, c := workers[0], workers[1], workers[2]
	if stats := a.TakeCommandQueueStats(); stats != (CommandQueueStats{Capacity: workerMessageCapacity}) || a.messages.Load() != nil {
		t.Fatal("sampling initialized an unused inbox", stats)
	}
	var received [3]int
	add := func(w *Worker, id int64) {
		if err := SendRequest(w, id, id, func(dst *Worker, e Entity, id int64) {
			if dst != c || e.EntityID() != id {
				t.Fatal("wrong delivery")
			}
			received[id]++
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.CreateEntity(person(1, -100)); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateEntity(person(2, 100)); err != nil {
		t.Fatal(err)
	}
	for range workerMessageCapacity {
		add(b, 1)
		add(b, 2)
	}
	moveMessageEntity(t, a, c, 1, 110)
	if err := SendRequest(b, 1, 1, func(*Worker, Entity, int) {}); !errors.Is(err, ErrWorkerBusy) {
		t.Fatal("full destination", err)
	}
	if stats := a.TakeCommandQueueStats(); stats.Pending != 0 || stats.PeakPending != stats.Capacity || stats.Reserved != stats.Capacity {
		t.Fatal("lost original admission pressure", stats)
	}
	driveWorker(t, c)
	if stats := c.TakeCommandQueueStats(); stats.Pending != stats.Capacity || stats.PeakPending != 2*stats.Capacity || stats.RejectedFull != 1 {
		t.Fatal("lost transferred peak", stats)
	}
	if received[1]+received[2] != workerMessageCapacity {
		t.Fatal("unbounded drain", received)
	}
	driveWorker(t, c)
	if received[1] != workerMessageCapacity || received[2] != workerMessageCapacity {
		t.Fatal("lost accepted work", received)
	}
	if a.messaging().reserved.Load() != 0 || c.messaging().reserved.Load() != 0 {
		t.Fatal("leaked reservations")
	}
	if stats := c.TakeCommandQueueStats(); stats.Pending != 0 || stats.PeakPending != stats.Capacity || stats.RejectedFull != 0 {
		t.Fatal("new interval did not start at previous depth", stats)
	}
	if stats := c.TakeCommandQueueStats(); stats.PeakPending != 0 || b.WorkerMessagingStats().Rejected != 1 {
		t.Fatal("reset affected cumulative totals or retained an old peak", stats)
	}
}

func TestWorkerMessagesConcurrentAdmission(t *testing.T) {
	s := NewServer(ServerConfig{})
	w := s.Worker()
	if err := w.CreateEntity(person(1, 0)); err != nil {
		t.Fatal(err)
	}
	const senders = 8
	var next [senders]int
	var wg sync.WaitGroup
	for i := range senders {
		wg.Go(func() {
			for j := range workerMessageCapacity / senders {
				if err := SendRequest(w, 1, j, func(_ *Worker, _ Entity, n int) {
					if n != next[i] {
						t.Errorf("sender %d received %d before %d", i, n, next[i])
					}
					next[i]++
				}); err != nil {
					t.Error(err)
					return
				}
				_ = w.WorkerMessagingStats()
			}
		})
	}
	wg.Wait()
	if err := SendRequest(w, 1, 0, func(*Worker, Entity, int) {}); !errors.Is(err, ErrWorkerBusy) {
		t.Fatal(err)
	}
	driveWorker(t, w)
	if stats := s.WorkerMessagingStats(); stats.Accepted != workerMessageCapacity || stats.Executed != stats.Accepted || stats.Rejected != 1 {
		t.Fatal(stats)
	}
}

func TestWorkerMessagesShutdown(t *testing.T) {
	for _, s := range []*Server{NewServer(ServerConfig{}), testWorkers(t)[0].gateway.root} {
		w := s.Workers()[0]
		if err := w.CreateEntity(person(1, -100)); err != nil {
			t.Fatal(err)
		}
		handle := func(*Worker, Entity, int) { t.Error("called during shutdown") }
		if err := SendRequest(w, 1, 0, handle); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := s.Run(ctx); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if err := SendRequest(w, 1, 0, handle); !errors.Is(err, ErrServerNotRunning) {
			t.Fatal(err)
		}
		if m := w.messaging(); m.ready.Load() || m.pending != nil || m.stats.expired.Load() != 1 {
			t.Fatal("retained requests")
		}
	}
}

func TestWorkerMessagesIndependentTicks(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	if err := a.CreateEntity(person(1, -100)); err != nil {
		t.Fatal(err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	if err := SendRequest(b, 1, 0, func(*Worker, Entity, int) {
		close(started)
		<-release
	}); err != nil {
		t.Fatal(err)
	}
	go func() {
		done <- a.step(.05, 50*time.Millisecond)
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("request did not run", err)
	}
	defer func() {
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	progress := make(chan error, 1)
	go func() {
		err := SendRequest(b, 1, 1, func(*Worker, Entity, int) {})
		if err == nil {
			err = b.step(.05, 50*time.Millisecond)
		}
		progress <- err
	}()
	select {
	case err := <-progress:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("send or peer tick waited for a handler")
	}
}
