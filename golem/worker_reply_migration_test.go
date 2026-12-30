package golem

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestWorkerRepliesSimultaneousMigration(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		name := "single"
		if grouped {
			name = "groups"
		}
		t.Run(name, func(t *testing.T) {
			workers := testWorkers(t)
			a, b, c := workers[0], workers[1], workers[2]
			source, target := person(1, -101), person(2, 101)
			if err := a.CreateEntity(source); err != nil {
				t.Fatal(err)
			}
			if err := c.CreateEntity(target); err != nil {
				t.Fatal(err)
			}
			left, right := int64(1), int64(2)
			if grouped {
				left, right = 3, 4 // Both endpoints ride as non-lead members.
				if err := a.CreateEntity(person(left, -100)); err != nil {
					t.Fatal(err)
				}
				if err := c.CreateEntity(person(right, 100)); err != nil {
					t.Fatal(err)
				}
				if err := a.SetAuthorityGroup(left, 1); err != nil {
					t.Fatal(err)
				}
				if err := c.SetAuthorityGroup(right, 2); err != nil {
					t.Fatal(err)
				}
			}
			var ran, followed, fixed []int
			for _, w := range workers {
				RegisterEntityWorkerCommand(w, func(from WorkerID, e *walkingEntity, cmd testEntityCommand) (any, error) {
					if w != b || from != a.id || e != target || target.srv != b.Server {
						t.Fatal("wrong origin or target", from, w.id)
					}
					ran = append(ran, cmd.N)
					return tradeReply{cmd.N}, nil
				})
			}
			for i := range 12 {
				cmd := testEntityCommand{N: i}
				var err error
				if i%2 == 0 {
					err = RequestWorkerCommandFrom(t.Context(), a, 1, WorkerEntityTarget(2), cmd,
						func(dst *Worker, e Entity, r tradeReply, err error) {
							if dst != c || source.srv != c.Server || e != source || r.Quantity != i || err != nil {
								t.Fatal("wrong source or reply", dst.id, e, r, err)
							}
							if grouped {
								if lead, ok := dst.AuthorityGroup(1); !ok || lead != left {
									t.Fatal("callback observed incomplete group")
								}
							}
							followed = append(followed, r.Quantity)
						})
				} else {
					err = RequestWorkerCommand(t.Context(), a, WorkerEntityTarget(2), cmd, func(r tradeReply, err error) {
						if err != nil || r.Quantity != i {
							t.Fatal(r, err)
						}
						fixed = append(fixed, r.Quantity)
					})
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			// Both offers are outstanding before either commits.
			l := a.Teleport(left, TeleportTarget{Position: p.Vec3{X: -20}})
			r := c.Teleport(right, TeleportTarget{Position: p.Vec3{X: 20}})
			acceptGroup(t, b)
			if err := <-l; err != nil {
				t.Fatal(err)
			}
			if err := <-r; err != nil {
				t.Fatal(err)
			}
			moveMessageEntity(t, b, c, left, 100)
			moveMessageEntity(t, b, a, right, -100)
			moveMessageEntity(t, a, b, right, 10)
			driveWorker(t, b)
			if !slices.Equal(ran, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}) || len(followed)+len(fixed) != 0 {
				t.Fatal(ran, followed, fixed)
			}
			// The ready replies must follow another round trip before any
			// intervening tick, without pulling fixed callbacks off the sender.
			moveMessageEntity(t, c, a, left, -110)
			moveMessageEntity(t, a, c, left, 110)
			driveWorker(t, c)
			if !slices.Equal(followed, []int{0, 2, 4, 6, 8, 10}) || len(fixed) != 0 || a.WorkerMessagingStats().PendingReplies != 6 {
				t.Fatal(followed, fixed)
			}
			driveWorker(t, a)
			if !slices.Equal(fixed, []int{1, 3, 5, 7, 9, 11}) || a.gateway.root.WorkerMessagingStats().PendingReplies != 0 {
				t.Fatal(fixed)
			}
		})
	}
}

func TestWorkerRepliesStaleSource(t *testing.T) {
	for _, workers := range [][]*Worker{{NewServer(ServerConfig{}).Worker()}, testWorkers(t)} {
		origin := workers[0]
		origin.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
		source := person(1, -100)
		if err := origin.CreateEntity(source); err != nil {
			t.Fatal(err)
		}
		target := workers[len(workers)-1]
		RegisterWorkerCommand(target, func(WorkerID, testWorkerCommand) (any, error) { return tradeReply{42}, nil })
		var callbacks int
		for i := range 2 {
			err := RequestWorkerCommandFrom(t.Context(), origin, 1, WorkerTarget(target.id), testWorkerCommand{},
				func(w *Worker, e Entity, r tradeReply, err error) {
					callbacks++
					if i == 0 {
						if e != source || err != nil || r.Quantity != 42 || w.Server != source.srv {
							t.Fatal("first reply", e, r, err)
						}
						w.DeleteEntity(1)
						if err := w.CreateEntity(source); err != nil {
							t.Fatal(err)
						}
					} else if w != origin || e != nil || r != (tradeReply{}) || !errors.Is(err, ErrWorkerSourceStale) {
						t.Fatal("reply reached replacement", w.id, e, r, err)
					}
				})
			if err != nil {
				t.Fatal(err)
			}
		}
		if target != origin {
			driveWorker(t, target)
			moveMessageEntity(t, origin, workers[1], 1, 0)
			driveWorker(t, workers[1])
			if callbacks != 1 {
				t.Fatal("stale callback ran off sender")
			}
		}
		driveWorker(t, origin)
		if callbacks != 2 || origin.WorkerMessagingStats().PendingReplies != 0 {
			t.Fatal(callbacks)
		}
	}
}

func TestWorkerRepliesMigratedCancellation(t *testing.T) {
	workers := testWorkers(t)
	a, b, c := workers[0], workers[1], workers[2]
	source := person(1, -100)
	if err := a.CreateEntity(source); err != nil {
		t.Fatal(err)
	}
	RegisterWorkerCommand(c, func(WorkerID, testWorkerCommand) (any, error) {
		t.Error("canceled command executed")
		return nil, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	var callbacks int
	err := RequestWorkerCommandFrom(ctx, a, 1, WorkerTarget(c.id), testWorkerCommand{}, func(w *Worker, e Entity, v tradeReply, err error) {
		callbacks++
		if w != b || e != source || v != (tradeReply{}) || !errors.Is(err, context.Canceled) {
			t.Fatal("wrong cancellation callback", w.id, e, v, err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	moveMessageEntity(t, a, b, 1, 0)
	cancel()
	driveWorker(t, b) // Neither the sender nor the target ticks.
	if stats := a.WorkerMessagingStats(); callbacks != 1 || stats.Cancellations != 1 || stats.PendingReplies != 0 {
		t.Fatal(callbacks, stats)
	}
	driveWorker(t, c)
	driveWorker(t, a)
	driveWorker(t, b)
	if callbacks != 1 || c.WorkerMessagingStats().Expired != 1 {
		t.Fatal("late callback or delivery")
	}
}

func TestWorkerRepliesSaturatedMigration(t *testing.T) {
	workers := testWorkers(t)
	a, b, c := workers[0], workers[1], workers[2]
	RegisterWorkerCommand(c, func(_ WorkerID, cmd testWorkerCommand) (any, error) {
		return tradeReply{cmd.N}, nil
	})
	var next [2]int
	for i, owner := range []*Worker{a, b} {
		src := person(int64(i+1), float64(i*100-100))
		if err := owner.CreateEntity(src); err != nil {
			t.Fatal(err)
		}
		for n := range workerReplyCapacity {
			err := RequestWorkerCommandFrom(t.Context(), owner, src.EntityID(), WorkerTarget(c.id), testWorkerCommand{n}, func(w *Worker, e Entity, v tradeReply, err error) {
				if err != nil || w != b || e != src || n != next[i] || v.Quantity != n {
					t.Fatal("wrong callback", i, n, w.id, next[i], v, err)
				}
				next[i]++
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		driveWorker(t, c)
	}
	moveMessageEntity(t, a, b, 1, -10)
	if len(a.messaging().replyQueue().sources) != 0 || len(b.messaging().replyQueue().sources) != 2 {
		t.Fatal("migrated reply sources were not indexed at the destination")
	}
	driveWorker(t, b)
	if got := a.gateway.root.WorkerMessagingStats(); next[0]+next[1] != workerReplyCapacity || got.PendingReplies != workerReplyCapacity {
		t.Fatal("unbounded drain or lost reservation", next, got)
	}
	driveWorker(t, b)
	if next != [2]int{workerReplyCapacity, workerReplyCapacity} || a.gateway.root.WorkerMessagingStats().PendingReplies != 0 {
		t.Fatal("missing callbacks", next)
	}
	if len(b.messaging().replyQueue().sources) != 0 {
		t.Fatal("completed replies retained source lifetimes")
	}
}

func TestWorkerRepliesConcurrentMigration(t *testing.T) {
	workers := testWorkers(t)
	a, b, c := workers[0], workers[1], workers[2]
	groupPeople(t, a, 1, 2)
	if err := a.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	const requests = 2048
	RegisterWorkerCommand(c, func(_ WorkerID, cmd testWorkerCommand) (any, error) {
		return tradeReply{cmd.N}, nil
	})
	var wg sync.WaitGroup
	start, sent := make(chan struct{}), make(chan struct{})
	// Admit one request before racing. Otherwise the scheduler may run
	// every attempt during one suspension, when ErrAuthority is correct.
	first := make(chan struct{})
	var accepted, completed int
	wg.Go(func() {
		defer close(sent)
		<-start
		for i := range requests {
			owner := a.messageAuthority(2).worker
			if owner == nil {
				owner = a
			} // Suspension explicitly revokes local request authority.
			err := RequestWorkerCommandFrom(t.Context(), owner, 2, WorkerTarget(c.id), testWorkerCommand{i}, func(w *Worker, e Entity, v tradeReply, err error) {
				if err != nil || w != a || e == nil || e.EntityID() != 2 || v.Quantity != i {
					t.Fatalf("misrouted reply %d on %d: %v, %v", i, w.id, v, err)
				}
				completed++
			})
			if i == 0 {
				close(first)
			}
			if err == nil {
				accepted++
			} else if !errors.Is(err, ErrAuthority) {
				t.Error(err)
				return
			}
		}
	})
	wg.Go(func() {
		<-start
		for {
			select {
			case <-sent:
				c.drainRequests()
				return
			default:
				c.drainRequests()
				runtime.Gosched()
			}
		}
	})
	close(start)
	<-first
	for range 24 {
		moveMessageEntity(t, a, b, 1, 0)
		moveMessageEntity(t, b, a, 1, -95)
	}
	wg.Wait()
	driveWorker(t, a)
	driveWorker(t, b)
	if stats := a.gateway.root.WorkerMessagingStats(); accepted == 0 || completed != accepted || stats.PendingReplies != 0 || int(stats.Executed) != accepted {
		t.Fatal(accepted, completed, stats)
	}
}
