package golem

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

type tradeReply struct{ Quantity int }

func TestWorkerRepliesLazy(t *testing.T) {
	w := NewServer(ServerConfig{}).Worker()
	RegisterWorkerCommand(w, func(WorkerID, testWorkerCommand) (any, error) { return tradeReply{42}, nil })
	if err := SendWorkerCommand(w, WorkerTarget(0), testWorkerCommand{}); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, w)
	if w.messaging().replies.Load() != nil || w.WorkerMessagingStats().Executed != 1 {
		t.Fatal("one-way command allocated reply tracking")
	}
}

func TestWorkerRepliesOrdinary(t *testing.T) {
	w := NewServer(ServerConfig{}).Worker()
	source := person(1, 0)
	if err := w.CreateEntity(source); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("trade denied")
	var calls []int
	RegisterWorkerCommand(w, func(from WorkerID, c testWorkerCommand) (any, error) {
		if from != 0 {
			t.Fatal("wrong origin", from)
		}
		calls = append(calls, c.N)
		switch c.N {
		case 2:
			return tradeReply{2}, failure
		case 3:
			return "wrong type", nil
		}
		return tradeReply{c.N}, nil
	})
	RegisterEntityWorkerCommand(w, func(_ WorkerID, target *walkingEntity, c testEntityCommand) (any, error) {
		if target != source {
			t.Fatal("wrong target")
		}
		calls = append(calls, c.N)
		return tradeReply{c.N}, nil
	})
	for i, want := range []error{nil, failure, ErrWorkerCommandType} {
		err := RequestWorkerCommand(t.Context(), w, WorkerTarget(0), testWorkerCommand{i + 1}, func(result tradeReply, err error) {
			if !errors.Is(err, want) || (i == 2 && result != (tradeReply{})) || (i != 2 && result.Quantity != i+1) {
				t.Fatalf("request %d returned %+v, %v", i, result, err)
			}
			calls = append(calls, -i-1)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	err := RequestWorkerCommandFrom(t.Context(), w, 1, WorkerEntityTarget(1), testEntityCommand{N: 4},
		func(dst *Worker, e Entity, result tradeReply, err error) {
			if dst != w || e != source || err != nil || result.Quantity != 4 || source.ticks != 0 {
				t.Fatal("wrong local callback", result, err)
			}
			calls = append(calls, -4)
			// A callback may submit another request, deferred to the next tick.
			if err := RequestWorkerCommand(t.Context(), w, WorkerTarget(0), testWorkerCommand{5}, func(v tradeReply, err error) {
				if err != nil || v.Quantity != 5 || source.ticks != 1 {
					t.Fatal(v, err, source.ticks)
				}
				calls = append(calls, -5)
			}); err != nil {
				t.Fatal(err)
			}
		})
	if err != nil || len(calls) != 0 || w.WorkerMessagingStats().PendingReplies != 4 {
		t.Fatal("inline dispatch or missing reservation", err, calls)
	}
	driveWorker(t, w)
	driveWorker(t, w)
	driveWorker(t, w)
	if !slices.Equal(calls, []int{1, 2, 3, 4, -1, -2, -3, -4, 5, -5}) || w.WorkerMessagingStats().PendingReplies != 0 {
		t.Fatal(calls, w.WorkerMessagingStats())
	}
}

func TestWorkerRepliesAdmission(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	if err := b.CreateEntity(person(1, 0)); err != nil {
		t.Fatal(err)
	}
	RegisterWorkerCommand(b, func(WorkerID, testWorkerCommand) (any, error) {
		t.Fatal("rejected request ran")
		return nil, nil
	})
	done := func(tradeReply, error) { t.Error("rejected request completed") }
	sourceDone := func(*Worker, Entity, tradeReply, error) { t.Error("invalid source completed") }
	cmd, target, ctx := testWorkerCommand{}, WorkerTarget(b.id), t.Context()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if err := RequestWorkerCommand(ctx, nil, target, cmd, done); !errors.Is(err, ErrWorkerUnavailable) {
		t.Fatal(err)
	}
	if err := RequestWorkerCommand(nil, a, target, cmd, done); err == nil {
		t.Fatal("nil context accepted")
	}
	tests := []struct{ got, want error }{
		{RequestWorkerCommand[tradeReply](ctx, a, target, cmd, nil), ErrWorkerCommandHandler},
		{RequestWorkerCommandFrom[tradeReply](ctx, a, 1, target, cmd, nil), ErrWorkerCommandHandler},
		{RequestWorkerCommandFrom(ctx, a, 0, target, cmd, sourceDone), ErrAuthority},
		{RequestWorkerCommandFrom(ctx, a, 1, target, cmd, sourceDone), ErrAuthority},
		{RequestWorkerCommand(ctx, a, WorkerTarget(-1), cmd, done), ErrWorkerUnavailable},
		{RequestWorkerCommand(ctx, a, WorkerTarget(a.id), cmd, done), ErrWorkerCommandHandler},
		{RequestWorkerCommand(ctx, a, WorkerEntityTarget(1), cmd, done), ErrWorkerCommandType},
		{RequestWorkerCommand(cancelled, a, target, cmd, done), context.Canceled},
		{RequestWorkerCommand(expired, a, target, cmd, done), context.DeadlineExceeded},
	}
	for _, tt := range tests {
		if !errors.Is(tt.got, tt.want) {
			t.Errorf("got %v, want %v", tt.got, tt.want)
		}
	}
	driveWorker(t, b)
	driveWorker(t, a)
	if got := a.WorkerMessagingStats(); got != (WorkerMessagingStats{Rejected: uint64(len(tests) + 1)}) || len(a.messaging().replies.Load().pending) != 0 {
		t.Fatal("leaked rejected requests", got)
	}
}

func TestWorkerRepliesDestinationRevalidation(t *testing.T) {
	workers := testWorkers(t)
	a, b, c := workers[0], workers[1], workers[2]
	target := person(1, -100)
	if err := a.CreateEntity(target); err != nil {
		t.Fatal(err)
	}
	register := func(w *Worker) {
		RegisterEntityWorkerCommand(w, func(WorkerID, Entity, testEntityCommand) (any, error) {
			t.Error("invalidated handler ran")
			return nil, nil
		})
	}
	var callbacks int
	send := func(want error) {
		err := RequestWorkerCommand(t.Context(), b, WorkerEntityTarget(1), testEntityCommand{}, func(v tradeReply, err error) {
			if !errors.Is(err, want) || v != (tradeReply{}) {
				t.Fatalf("got %v, %v, want %v", v, err, want)
			}
			callbacks++
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	register(a)
	send(ErrWorkerCommandHandler)
	moveMessageEntity(t, a, c, 1, 100)
	driveWorker(t, c)
	register(c)
	send(ErrWorkerCommandType)
	RegisterEntityWorkerCommand(c, func(WorkerID, *e2eEntity, testEntityCommand) (any, error) {
		t.Error("wrong type reached handler")
		return nil, nil
	})
	driveWorker(t, c)
	register(c)
	send(ErrAuthority)
	c.DeleteEntity(1)
	if err := c.CreateEntity(target); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, c)
	if callbacks != 0 || b.WorkerMessagingStats().PendingReplies != 3 {
		t.Fatal("completion escaped sender tick")
	}
	driveWorker(t, b)
	if callbacks != 3 || b.WorkerMessagingStats().PendingReplies != 0 {
		t.Fatal("missing completion")
	}
}

func TestWorkerRepliesTickDrivenExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := testWorkers(t)
		a, c := workers[0], workers[2]
		var got, ran []int
		RegisterWorkerCommand(c, func(_ WorkerID, cmd testWorkerCommand) (any, error) {
			ran = append(ran, cmd.N)
			return tradeReply{cmd.N}, nil
		})
		send := func(ctx context.Context, n int, want error) {
			if err := RequestWorkerCommand(ctx, a, WorkerTarget(c.id), testWorkerCommand{n}, func(r tradeReply, err error) {
				if !errors.Is(err, want) || (want == nil && r.Quantity != n) || (want != nil && r != (tradeReply{})) {
					t.Fatalf("%d: got %v %v, want %v", n, r, err, want)
				}
				got = append(got, n)
			}); err != nil {
				t.Fatal(err)
			}
		}
		send(t.Context(), 1, context.DeadlineExceeded)
		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		send(short, 2, context.DeadlineExceeded)
		long, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		send(long, 3, nil)
		cancelled, stop := context.WithCancel(t.Context())
		send(cancelled, 4, context.Canceled)
		stop()
		driveWorker(t, a)
		time.Sleep(5*time.Second - time.Nanosecond)
		driveWorker(t, a)
		if !slices.Equal(got, []int{4, 2}) {
			t.Fatal("deadline order", got)
		}
		time.Sleep(time.Nanosecond)
		driveWorker(t, a)
		if !slices.Equal(got, []int{4, 2, 1}) {
			t.Fatal("default timeout", got)
		}
		driveWorker(t, c)
		time.Sleep(6 * time.Second) // An on-time result wins even if its callback is delayed.
		driveWorker(t, a)
		if !slices.Equal(got, []int{4, 2, 1, 3}) || !slices.Equal(ran, []int{3}) {
			t.Fatal(got, ran)
		}
		want := WorkerMessagingStats{Accepted: 4, Executed: 1, Expired: 3, Cancellations: 1, Timeouts: 2}
		if stats := a.gateway.root.WorkerMessagingStats(); stats != want {
			t.Fatal(stats)
		}
	})
}

func TestWorkerRepliesLateResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := testWorkers(t)
		a, b := workers[0], workers[1]
		started, release := make(chan struct{}), make(chan struct{})
		RegisterWorkerCommand(b, func(WorkerID, testWorkerCommand) (any, error) {
			started <- struct{}{}
			<-release
			return tradeReply{100}, nil
		})
		var callbacks int
		for i, want := range []error{context.Canceled, context.DeadlineExceeded, context.Canceled, context.DeadlineExceeded} {
			ctx, cancel := context.WithCancel(t.Context())
			err := RequestWorkerCommand(ctx, a, WorkerTarget(b.id), testWorkerCommand{i}, func(v tradeReply, err error) {
				if !errors.Is(err, want) || v != (tradeReply{}) {
					t.Fatalf("late result %v, %v", v, err)
				}
				callbacks++
			})
			if err != nil {
				t.Fatal(err)
			}
			finished := make(chan error, 1)
			go func() { finished <- b.step(.05, 50*time.Millisecond) }()
			<-started
			if want == context.Canceled {
				cancel()
			} else {
				time.Sleep(5 * time.Second)
			}
			if i < 2 {
				driveWorker(t, a) // No waiting for a blocked handler.
				if callbacks != i+1 {
					t.Fatal("completion blocked on remote gameplay")
				}
			}
			release <- struct{}{}
			if err := <-finished; err != nil {
				t.Fatal(err)
			}
			driveWorker(t, a)
			cancel()
			if callbacks != i+1 {
				t.Fatal("missing or duplicate callback", callbacks)
			}
		}
		if got := a.WorkerMessagingStats(); got.PendingReplies != 0 || got.Timeouts != 2 || got.Cancellations != 2 {
			t.Fatal(got)
		}
	})
}

func TestWorkerRepliesCapacity(t *testing.T) {
	workers := testWorkers(t)
	a, b, c := workers[0], workers[1], workers[2]
	for _, w := range workers {
		RegisterWorkerCommand(w, func(_ WorkerID, c testWorkerCommand) (any, error) {
			return tradeReply{c.N}, nil
		})
	}
	var next int
	send := func(target *Worker, n int) error {
		return RequestWorkerCommand(t.Context(), a, WorkerTarget(target.id), testWorkerCommand{n}, func(r tradeReply, err error) {
			if err != nil || n != next || r.Quantity != next {
				t.Fatalf("out of order or miscorrelated reply %d: %+v %v, want %d", n, r, err, next)
			}
			next++
		})
	}
	for range workerMessageCapacity {
		if err := SendWorkerCommand(b, WorkerTarget(c.id), testWorkerCommand{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := send(c, -1); !errors.Is(err, ErrWorkerBusy) || a.WorkerMessagingStats().PendingReplies != 0 {
		t.Fatal("failed admission kept a reply slot", err)
	}
	for i := range workerReplyCapacity {
		if err := send(b, i); err != nil {
			t.Fatal(i, err)
		}
	}
	driveWorker(t, b)
	// All results are ready. The command queue is empty, the reserved reply
	// slots must still be held, and a full return inbox cannot lose a reply.
	if err := send(b, -1); !errors.Is(err, ErrWorkerBusy) || b.messaging().reserved.Load() != 0 {
		t.Fatal("saturated reply queue admitted a request", err)
	}
	for range workerMessageCapacity {
		if err := SendWorkerCommand(b, WorkerTarget(a.id), testWorkerCommand{}); err != nil {
			t.Fatal(err)
		}
	}
	driveWorker(t, a)
	if next != workerReplyCapacity || a.WorkerMessagingStats().PendingReplies != 0 {
		t.Fatal("lost reply on saturation", next)
	}
	if err := send(b, next); err != nil {
		t.Fatal("reply slot not returned", err)
	}
	driveWorker(t, c)
	driveWorker(t, b)
	driveWorker(t, a)
	if got := a.WorkerMessagingStats(); next != workerReplyCapacity+1 || got.Rejected != 2 || got.PendingReplies != 0 {
		t.Fatal(next, got)
	}
}

func TestWorkerRepliesShutdown(t *testing.T) {
	for _, s := range []*Server{NewServer(ServerConfig{}), testWorkers(t)[0].gateway.root} {
		workers := s.Workers()
		w, dst := workers[0], workers[len(workers)-1]
		if err := w.CreateEntity(person(1, -100)); err != nil {
			t.Fatal(err)
		}
		RegisterWorkerCommand(dst, func(WorkerID, testWorkerCommand) (any, error) { return tradeReply{9}, nil })
		send := func() error {
			return RequestWorkerCommandFrom(t.Context(), w, 1, WorkerTarget(dst.id), testWorkerCommand{},
				func(*Worker, Entity, tradeReply, error) { t.Error("callback during shutdown") })
		}
		if err := send(); err != nil {
			t.Fatal(err)
		}
		dst.dispatchRequests(dst.messaging()) // A returned result awaiting its callback.
		if err := send(); err != nil {
			t.Fatal(err)
		}
		if dst != w {
			moveMessageEntity(t, w, workers[1], 1, 0)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := s.Run(ctx); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if err := send(); !errors.Is(err, ErrServerNotRunning) {
			t.Fatal("admitted after shutdown", err)
		}
		for _, w := range workers {
			m := w.messaging()
			q := m.replies.Load()
			if m.reserved.Load() != 0 || q != nil && (q.pending != nil || q.local != nil || q.spare != nil || q.poll.Load()) {
				t.Fatal("retained reply state", w.id)
			}
		}
		if got := s.WorkerMessagingStats(); got.PendingReplies != 0 || got.Cancellations != 1 || got.Expired != 1 {
			t.Fatal(got)
		}
	}
}

func TestWorkerRepliesShutdownInHandler(t *testing.T) {
	for _, s := range []*Server{NewServer(ServerConfig{}), testWorkers(t)[0].gateway.root} {
		workers := s.Workers()
		w, dst := workers[0], workers[len(workers)-1]
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		RegisterWorkerCommand(dst, func(WorkerID, testWorkerCommand) (any, error) {
			cancel()
			<-s.runCtx.Done() // Shutdown starts before the handler returns.
			return tradeReply{42}, nil
		})
		if err := RequestWorkerCommand(t.Context(), w, WorkerTarget(dst.id), testWorkerCommand{}, func(tradeReply, error) {
			t.Error("callback after shutdown")
		}); err != nil {
			cancel()
			t.Fatal(err)
		}
		err := s.Run(ctx)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if got := s.WorkerMessagingStats(); got.PendingReplies != 0 || got.Cancellations != 1 || got.Executed != 1 {
			t.Fatal("late result won after shutdown", got)
		}
	}
}
