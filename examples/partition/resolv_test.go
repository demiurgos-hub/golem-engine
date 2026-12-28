package partition_test

import (
	"slices"
	"testing"

	game "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	resolv "github.com/demiurgos-hub/golem-engine/golem/collision/resolv"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

type triggerWalker struct {
	*game.SyncedWalker
	enters, exits           int
	localStays, remoteStays int
}

// OnTriggerEnter counts fresh overlaps across all owners of this walker.
func (e *triggerWalker) OnTriggerEnter(golem.Entity) { e.enters++ }

// OnTriggerExit counts separations, including those after a teleport.
func (e *triggerWalker) OnTriggerExit(golem.Entity) { e.exits++ }

// OnTriggerStay distinguishes local partners from projected partners.
func (e *triggerWalker) OnTriggerStay(other golem.Entity) {
	if other == nil {
		return
	}
	if _, ok := e.Server().Get(other.EntityID()); ok {
		e.localStays++
	} else {
		e.remoteStays++
	}
}

// The trigger travels with a solid follower. Its partner stays behind and
// observes the same overlap through both changes between local and remote.
func TestResolvGroupContactAcrossReversal(t *testing.T) {
	s := newRegions(t, golem.ServerConfig{})
	workers := s.Workers()
	left, right, far := workers[0], workers[1], workers[2]
	for _, w := range workers {
		game.NewWorkerRuntime(w)
		w.SetCollisionBackend(resolv.New())
		w.EnableContactEvents()
	}
	zone := &triggerWalker{SyncedWalker: game.NewSyncedWalker(-.25, 0, 0, 1, 1)}
	stationary := &triggerWalker{SyncedWalker: game.NewSyncedWalker(-.75, 0, 0, 2, 2)}
	check(t, left.CreateEntity(zone))
	check(t, left.CreateEntity(stationary))
	check(t, left.CreateEntity(game.NewSyncedWalker(-.25, 3, 0, 0, 3)))
	check(t, left.SetAuthorityGroup(1, 3))
	left.CollisionBackend().Add(1, collision.Circle{R: 1}, 1, 2, true)
	left.CollisionBackend().Add(2, collision.Circle{R: .75}, 2, 1, false)
	left.CollisionBackend().Add(3, collision.AABB{W: .5, H: .5}, 4, 8, false)
	right.CollisionBackend().Add(-1, collision.AABB{W: .5, H: .5}, 8, 4, false)
	right.CollisionBackend().Update(-1, .625, 3)
	ctx := startGame(t, s)
	waitOnWorker(t, ctx, left, func() bool { return zone.localStays > 0 && stationary.localStays > 0 })
	waitOnWorker(t, ctx, right, func() bool { _, ok := right.Replica(2); return ok })
	target := golem.TeleportTarget{Position: p.Vec3{X: .25}}
	if err := teleport(t, ctx, left, 1, target); err == nil {
		t.Fatal("solid follower passed through obstacle")
	}
	target.Placement.MaxPenetration = .125
	check(t, teleport(t, ctx, left, 1, target))
	waitOnWorker(t, ctx, right, func() bool { return zone.remoteStays > 0 })
	waitOnWorker(t, ctx, left, func() bool { return stationary.remoteStays > 0 })
	var stays int
	onWorker(t, ctx, right, func() {
		stays = zone.localStays
		b := right.CollisionBackend().(*resolv.ResolvBackend)
		if shape, layer, mask, trigger, ok := b.ShapeFor(1); !ok || !trigger || layer != 1 || mask != 2 || shape != (collision.Circle{R: 1}) {
			t.Errorf("wrong trigger registration: %v %d %d %v", shape, layer, mask, trigger)
		}
		if !slices.Contains(b.OverlapCircle(.25, 3, .01, 4), int64(3)) {
			t.Error("follower missing at landing")
		}
	})
	check(t, teleport(t, ctx, right, 1, golem.TeleportTarget{Position: p.Vec3{X: -.25}}))
	waitOnWorker(t, ctx, left, func() bool { return zone.localStays > stays })
	check(t, teleport(t, ctx, left, 1, golem.TeleportTarget{Position: p.Vec3{X: 70}}))
	for w, e := range map[*golem.Worker]*triggerWalker{left: stationary, far: zone} {
		waitOnWorker(t, ctx, w, func() bool { return e.exits != 0 })
		onWorker(t, ctx, w, func() {
			if e.enters != 1 || e.exits != 1 || e.Server() != w.Server {
				t.Errorf("Worker %d entity %d received %d enters and %d exits", w.ID(), e.EntityID(), e.enters, e.exits)
			}
		})
	}
}
