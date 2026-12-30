package golem

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

type testEntityCommand struct {
	From WorkerID // deliberately unrelated to the engine-supplied sender
	N    int
}
type testWorkerCommand struct{ N int }

type testMessageCompletion struct {
	cancelled bool
	calls     int
	result    any
	err       error
}

func (c *testMessageCompletion) active() bool { return !c.cancelled }
func (c *testMessageCompletion) complete(result any, err error) {
	c.calls++
	c.result, c.err = result, err
}

func TestWorkerCommandsOrdinaryTick(t *testing.T) {
	s := NewServer(ServerConfig{})
	w := s.Worker()
	e := person(1, 0)
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	var got []string
	s.OnMessage(func(*Session, []byte) { got = append(got, "input") })
	s.enqueueMessage(nil, nil)
	RegisterEntityWorkerCommand(w, func(from WorkerID, target Entity, cmd testEntityCommand) (any, error) {
		if from != 0 || target != e || cmd.From != 77 || e.ticks != 0 {
			t.Fatal("wrong origin, target or phase")
		}
		got = append(got, "entity")
		return nil, nil
	})
	RegisterWorkerCommand(w, func(from WorkerID, cmd testWorkerCommand) (any, error) {
		if from != 0 || e.ticks != 0 {
			t.Fatal("wrong origin or phase")
		}
		got = append(got, "worker")
		return nil, nil
	})
	if err := SendWorkerCommand(w, WorkerEntityTarget(1), testEntityCommand{From: 77}); err != nil {
		t.Fatal(err)
	}
	if err := SendWorkerCommand(w, WorkerTarget(0), testWorkerCommand{}); err != nil {
		t.Fatal(err)
	}
	if len(got) > 0 {
		t.Fatal("inline execution")
	}
	driveWorker(t, w)
	if len(got) != 3 || got[0] != "input" || !slices.Contains(got, "worker") || !slices.Contains(got, "entity") {
		t.Fatal(got)
	}
}

func TestWorkerCommandsAdmissionErrors(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	if err := b.CreateEntity(person(1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateEntity(&e2eEntity{id: 2}); err != nil {
		t.Fatal(err)
	}
	RegisterEntityWorkerCommand(b, func(WorkerID, *walkingEntity, testEntityCommand) (any, error) {
		t.Fatal("incompatible target")
		return nil, nil
	})
	RegisterWorkerCommand(a, func(WorkerID, testWorkerCommand) (any, error) { return nil, nil })
	tests := []struct {
		target  WorkerCommandTarget
		command any
		want    error
	}{
		{WorkerTarget(-1), testWorkerCommand{}, ErrWorkerUnavailable},
		{WorkerTarget(3), testWorkerCommand{}, ErrWorkerUnavailable},
		{WorkerTarget(1), testWorkerCommand{}, ErrWorkerCommandHandler},
		{WorkerTarget(1), testEntityCommand{}, ErrWorkerCommandType},
		{WorkerEntityTarget(1), testWorkerCommand{}, ErrWorkerCommandHandler},
		{WorkerEntityTarget(2), testEntityCommand{}, ErrWorkerCommandType},
		{WorkerEntityTarget(3), testEntityCommand{}, ErrAuthority},
		{WorkerEntityTarget(1), nil, ErrWorkerCommandType},
		{WorkerCommandTarget{}, testEntityCommand{}, ErrAuthority},
	}
	for _, tt := range tests {
		if err := SendWorkerCommand(a, tt.target, tt.command); !errors.Is(err, tt.want) {
			t.Errorf("%+v %T: got %v, want %v", tt.target, tt.command, err, tt.want)
		}
	}
	if err := SendWorkerCommand(nil, WorkerTarget(0), testWorkerCommand{}); !errors.Is(err, ErrWorkerUnavailable) {
		t.Fatal(err)
	}
	RegisterEntityWorkerCommand[testEntityCommand, *walkingEntity](b, nil)
	var done testMessageCompletion
	if err := sendWorkerCommand(a, WorkerEntityTarget(1), testEntityCommand{}, &done); !errors.Is(err, ErrWorkerCommandHandler) {
		t.Fatal(err)
	}
	driveWorker(t, b)
	if stats := a.gateway.root.WorkerMessagingStats(); stats.Rejected != uint64(len(tests)+1) || stats.Accepted != 0 || done.calls != 0 {
		t.Fatal(stats, done)
	}
}

func TestWorkerCommandsHandoffAndFixedTargets(t *testing.T) {
	workers := testWorkers(t)
	a, b, c := workers[0], workers[1], workers[2]
	e := person(1, -100)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	var moved, stayed []int
	for _, dst := range []*Worker{a, c} {
		RegisterEntityWorkerCommand(dst, func(from WorkerID, target *walkingEntity, cmd testEntityCommand) (any, error) {
			if from != b.id || dst != c || target != e || e.srv != c.Server {
				t.Fatal("wrong destination runtime")
			}
			moved = append(moved, cmd.N)
			return nil, nil
		})
		RegisterWorkerCommand(dst, func(from WorkerID, cmd testWorkerCommand) (any, error) {
			if from != a.id || dst != a {
				t.Fatal("fixed target followed entity")
			}
			stayed = append(stayed, cmd.N)
			return nil, nil
		})
	}
	send := func(n int) {
		if err := SendWorkerCommand(b, WorkerEntityTarget(1), testEntityCommand{N: n}); err != nil {
			t.Fatal(err)
		}
		if err := SendWorkerCommand(a, WorkerTarget(a.id), testWorkerCommand{N: n}); err != nil {
			t.Fatal(err)
		}
	}
	send(1)
	moveMessageEntity(t, a, c, 1, 100)
	send(2)
	moveMessageEntity(t, c, a, 1, -100)
	send(3)
	moveMessageEntity(t, a, c, 1, 110)
	driveWorker(t, c)
	if !slices.Equal(moved, []int{1, 2, 3}) || len(stayed) != 0 {
		t.Fatal(moved, stayed)
	}
	driveWorker(t, a)
	if !slices.Equal(stayed, moved) {
		t.Fatal(stayed)
	}
}

func TestWorkerCommandsAdmissionRacingHandoffs(t *testing.T) {
	workers := testWorkers(t)
	a, sender, c := workers[0], workers[1], workers[2]
	e := person(1, -100)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	var next int
	for _, w := range []*Worker{a, c} {
		RegisterEntityWorkerCommand(w, func(from WorkerID, target *walkingEntity, cmd testEntityCommand) (any, error) {
			if from != sender.id || target != e || w != a || cmd.N != next {
				t.Fatalf("delivery on %d from %d at %d, want %d", w.id, from, cmd.N, next)
			}
			next++
			return nil, nil
		})
	}
	start := make(chan struct{})
	done := make(chan error, 1)
	const count = 2048
	go func() {
		<-start
		for i := range count {
			if err := SendWorkerCommand(sender, WorkerEntityTarget(1), testEntityCommand{N: i}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	close(start)
	for range 24 {
		moveMessageEntity(t, a, c, 1, 100)
		moveMessageEntity(t, c, a, 1, -100)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	driveWorker(t, c)
	if next != count {
		t.Fatal("lost commands", next)
	}
}

func TestWorkerCommandsCompletionRevalidation(t *testing.T) {
	workers := testWorkers(t)
	a, b, c := workers[0], workers[1], workers[2]
	e := person(1, -100)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	var called int
	failure := errors.New("handler error")
	handler := func(_ WorkerID, target Entity, cmd testEntityCommand) (any, error) {
		called++
		return cmd.N, failure
	}
	RegisterEntityWorkerCommand(a, handler)
	send := func() *testMessageCompletion {
		done := new(testMessageCompletion)
		if err := sendWorkerCommand(b, WorkerEntityTarget(1), testEntityCommand{N: 12}, done); err != nil {
			t.Fatal(err)
		}
		return done
	}
	missing := send()
	moveMessageEntity(t, a, c, 1, 100)
	driveWorker(t, c)
	if missing.calls != 1 || !errors.Is(missing.err, ErrWorkerCommandHandler) {
		t.Fatal(missing)
	}
	RegisterEntityWorkerCommand(c, handler)
	incompatible := send()
	RegisterEntityWorkerCommand(c, func(WorkerID, *e2eEntity, testEntityCommand) (any, error) {
		t.Fatal("incompatible handler ran")
		return nil, nil
	})
	driveWorker(t, c)
	if incompatible.calls != 1 || !errors.Is(incompatible.err, ErrWorkerCommandType) {
		t.Fatal(incompatible)
	}
	RegisterEntityWorkerCommand(c, handler)
	success, cancelled := send(), send()
	cancelled.cancelled = true
	driveWorker(t, c)
	if success.calls != 1 || success.result != 12 || success.err != failure || cancelled.calls != 0 || called != 1 {
		t.Fatal(success, cancelled, called)
	}
	deleted := send()
	c.DeleteEntity(1)
	if err := c.CreateEntity(person(1, 100)); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, c)
	if deleted.calls != 1 || !errors.Is(deleted.err, ErrAuthority) || called != 1 {
		t.Fatal(deleted, called)
	}
	if got := a.gateway.root.WorkerMessagingStats(); got.Executed != 1 || got.Accepted != 5 || got.Expired != 4 {
		t.Fatal(got)
	}
}

func TestWorkerCommandsLifetimeWithinBatch(t *testing.T) {
	w := NewServer(ServerConfig{}).Worker()
	w.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
	if err := w.CreateEntity(person(1, 0)); err != nil {
		t.Fatal(err)
	}
	life := w.messageAuthority(1).lifetime
	remove := func(dst *Worker, e Entity) (any, error) {
		dst.DeleteEntity(1)
		return nil, dst.CreateEntity(person(1, 0))
	}
	var first, second testMessageCompletion
	if err := w.queueEntityMessage(1, life, remove, &first); err != nil {
		t.Fatal(err)
	}
	if err := w.queueEntityMessage(1, life, remove, &second); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, w)
	if first.calls != 1 || first.err != nil || second.calls != 1 || !errors.Is(second.err, ErrAuthority) {
		t.Fatal(first, second)
	}
	if err := w.queueEntityMessage(1, life, remove, nil); !errors.Is(err, ErrAuthority) {
		t.Fatal("reused stale lifetime", err)
	}
}

type testCommandProvider interface {
	Entity
	GetSyncedPerson() *walkingEntity
}
type testCommandWrapper struct {
	*walkingEntity
	getters int
}

func (e *testCommandWrapper) GetSyncedPerson() *walkingEntity {
	e.getters++
	return e.walkingEntity
}

func TestWorkerCommandsWrappedEntity(t *testing.T) {
	workers := testWorkers(t)
	a, c := workers[0], workers[2]
	e := &testCommandWrapper{walkingEntity: person(1, 100)}
	if err := c.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	RegisterEntityWorkerCommand(c, func(from WorkerID, target testCommandProvider, cmd testEntityCommand) (any, error) {
		if from != a.id || target.GetSyncedPerson() != e.walkingEntity {
			t.Fatal("wrong target")
		}
		return nil, nil
	})
	if err := SendWorkerCommand(a, WorkerEntityTarget(1), testEntityCommand{}); err != nil || e.getters != 0 {
		t.Fatal("send invoked gameplay", err)
	}
	driveWorker(t, c)
	if e.getters != 1 {
		t.Fatal("missing handler")
	}
}

func TestWorkerCommandsLiveTicks(t *testing.T) {
	workers := testWorkers(t)
	a, c := workers[0], workers[2]
	s := a.gateway.root
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got int
	RegisterWorkerCommand(c, func(from WorkerID, cmd testWorkerCommand) (any, error) {
		if from != a.id || cmd.N != got {
			t.Errorf("origin %d received %d before %d", from, cmd.N, got)
		}
		got++
		if got == workerMessageCapacity {
			cancel()
		}
		return nil, nil
	})
	for i := range workerMessageCapacity {
		if err := SendWorkerCommand(a, WorkerTarget(c.id), testWorkerCommand{i}); err != nil {
			t.Fatal(err)
		}
	}
	if err := SendWorkerCommand(a, WorkerTarget(c.id), testWorkerCommand{}); !errors.Is(err, ErrWorkerBusy) {
		t.Fatal("overload", err)
	}
	if err := s.Run(ctx); !errors.Is(err, context.Canceled) || got != workerMessageCapacity {
		t.Fatal(err, got)
	}
	if err := SendWorkerCommand(a, WorkerTarget(c.id), testWorkerCommand{}); !errors.Is(err, ErrServerNotRunning) {
		t.Fatal("shutdown", err)
	}
}
