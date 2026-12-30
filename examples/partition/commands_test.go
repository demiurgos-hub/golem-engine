package partition_test

import (
	"errors"
	"testing"

	game "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// Send during departure so the old Worker cannot drain either command before
// both partners move. The arrival bonus must stay behind the transferred prefix.
func TestGeneratedLapDuringGroupHandoff(t *testing.T) {
	s := newRegions(t, golem.ServerConfig{})
	workers := s.Workers()
	const lead, runner = 2, 1
	start, finish := workers[0], workers[2]
	check(t, start.CreateEntity(game.NewSyncedWalker(-10, 0, 0, 0, lead)))
	check(t, start.CreateEntity(game.NewSyncedWalker(-9, 0, 0, 0, runner)))
	check(t, start.SetAuthorityGroup(lead, runner))
	lap := make(chan game.RecordLapWorkerCommand, 1)
	routes := make([]*game.WorkerCommandRouter, len(workers))
	for i, w := range workers {
		r := game.NewWorkerRuntime(w).WorkerCommands
		routes[i] = r
		r.OnAwardSteps(func(from golem.WorkerID, target golem.Entity, cmd game.AwardStepsWorkerCommand) {
			e := target.(*game.SyncedWalker)
			if w != finish || e.Server() != w.Server || target.EntityID() != runner || (cmd.Steps == 7 && from != start.ID()) || (cmd.Steps == 1 && from != finish.ID()) {
				t.Errorf("wrong award route %d -> %d, target %d, award %d", from, w.ID(), e.EntityID(), cmd.Steps)
			}
			e.SetSteps(e.Steps() + cmd.Steps)
		})
		r.OnRequestSteps(func(from golem.WorkerID, e *game.SyncedWalker, cmd game.RequestStepsWorkerCommand) (game.RequestStepsWorkerReply, error) {
			if w != finish || from != start.ID() || e.EntityID() != runner || e.Server() != w.Server {
				t.Errorf("wrong request route %d -> %d for %d", from, w.ID(), e.EntityID())
			}
			return game.RequestStepsWorkerReply{Steps: e.Steps(), Token: cmd.Token}, nil
		})
		r.OnRecordLap(func(from golem.WorkerID, cmd game.RecordLapWorkerCommand) {
			if w != start || from != finish.ID() {
				t.Errorf("wrong lap route %d -> %d", from, w.ID())
			}
			lap <- cmd
		})
	}
	start.OnTransferSuspend(func(e golem.Entity, _ golem.WorkerID) {
		if e.EntityID() != lead {
			return
		}
		r := routes[start.ID()]
		if err := r.SendAwardSteps(runner, game.AwardStepsWorkerCommand{Steps: 7}); err != nil {
			t.Error(err)
		}
		cmd := game.RequestStepsWorkerCommand{Token: []byte("lap")}
		err := r.RequestStepsFrom(t.Context(), lead, runner, cmd, func(w *golem.Worker, source golem.Entity, reply game.RequestStepsWorkerReply, err error) {
			if err != nil || w != finish || source == nil || source.EntityID() != lead || source.(*game.SyncedWalker).Server() != w.Server || string(reply.Token) != "lap" {
				t.Errorf("incorrect reply on Worker %d: %+v, %v", w.ID(), reply, err)
				return
			}
			if err := routes[w.ID()].SendRecordLap(start.ID(), game.RecordLapWorkerCommand{WalkerID: source.EntityID(), Steps: reply.Steps}); err != nil {
				t.Error(err)
			}
		})
		if err != nil {
			t.Error(err)
		}
		clear(cmd.Token)
	})
	finish.OnArrival(func(e golem.Entity, _ golem.WorkerID) {
		if e.EntityID() == runner {
			if err := routes[finish.ID()].SendAwardSteps(runner, game.AwardStepsWorkerCommand{Steps: 1}); err != nil {
				t.Error(err)
			}
		}
	})
	ctx := startGame(t, s)
	check(t, teleport(t, ctx, start, lead, golem.TeleportTarget{Position: p.Vec3{X: 70}}))
	if got := receive(t, ctx, lap); got.WalkerID != lead || got.Steps != 7 {
		t.Fatalf("lap out of sequence: %+v", got)
	}
	onWorker(t, ctx, finish, func() {
		e, ok := finish.Get(runner)
		if !ok || e.(*game.SyncedWalker).Steps() != 8 {
			t.Error("missing arrival award")
		}
	})
	if stats := s.WorkerMessagingStats(); stats.Executed != 4 || stats.Forwarded != 2 || stats.PendingReplies != 0 {
		t.Fatalf("delivery counters: %+v", stats)
	}
}

func TestGeneratedRequestsRejectReusedWalkerIDs(t *testing.T) {
	for _, mode := range []string{"ordinary", "partitioned"} {
		t.Run(mode, func(t *testing.T) {
			cfg := golem.ServerConfig{TickRate: 50}
			var s *golem.Server
			if mode == "ordinary" {
				s = golem.NewServer(cfg)
			} else {
				s = newRegions(t, cfg)
			}
			origin := s.Workers()[0]
			commands := game.NewWorkerRuntime(origin).WorkerCommands
			commands.OnRequestSteps(func(_ golem.WorkerID, e *game.SyncedWalker, _ game.RequestStepsWorkerCommand) (game.RequestStepsWorkerReply, error) {
				if e.EntityID() != 3 {
					t.Errorf("request reached replacement %d", e.EntityID())
				}
				return game.RequestStepsWorkerReply{Steps: e.Steps()}, nil
			})
			create := func(id int64) { check(t, origin.CreateEntity(game.NewSyncedWalker(-10, 0, 42, 0, id))) }
			for id := int64(1); id <= 3; id++ {
				create(id)
			}
			staleSource, staleTarget := make(chan error, 1), make(chan error, 1)
			check(t, commands.RequestStepsFrom(t.Context(), 1, 3, game.RequestStepsWorkerCommand{}, func(w *golem.Worker, source golem.Entity, _ game.RequestStepsWorkerReply, err error) {
				if w != origin || source != nil {
					t.Error("completion bound to replacement source")
				}
				staleSource <- err
			}))
			check(t, commands.RequestSteps(t.Context(), 2, game.RequestStepsWorkerCommand{}, func(_ game.RequestStepsWorkerReply, err error) { staleTarget <- err }))
			for _, id := range []int64{1, 2} {
				origin.DeleteEntity(id)
				create(id)
			}
			ctx := startGame(t, s)
			if err := receive(t, ctx, staleSource); !errors.Is(err, golem.ErrWorkerSourceStale) {
				t.Fatalf("source reuse: %v", err)
			}
			if err := receive(t, ctx, staleTarget); !errors.Is(err, golem.ErrAuthority) {
				t.Fatalf("target reuse: %v", err)
			}
		})
	}
}
