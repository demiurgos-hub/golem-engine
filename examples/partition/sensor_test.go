package partition_test

import (
	"testing"

	solid "github.com/demiurgos-hub/golem-engine/examples/partition/world3d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// The sensor and its occupant change native collider handles together twice.
// After detachment each authority has to retire its own side of the overlap.
func TestBox3DSensorHandoffAndSeparation(t *testing.T) {
	s := newRegions(t, golem.ServerConfig{})
	worlds := boxRegions(t, s)
	workers := s.Workers()
	left, peer, far := workers[0], workers[1], workers[2]
	type counts struct{ enter, stay, exit int }
	observed := make([]counts, len(workers))
	for i, w := range workers {
		check(t, w.OnPhysicsContact(func(events []p.ContactEvent) {
			for _, e := range events {
				if e.Reason == p.Shutdown {
					continue
				}
				if w == peer || e.Pair.Kind != p.SensorContact || min(e.OwnerA, e.OwnerB) != 1 || max(e.OwnerA, e.OwnerB) != 2 {
					t.Errorf("unexpected contact on Worker %d: %+v", i, e)
				}
				switch e.Phase {
				case p.Enter:
					observed[i].enter++
				case p.Stay:
					observed[i].stay++
				case p.Exit:
					observed[i].exit++
				}
			}
		}))
	}
	world := worlds[0]
	for i, x := range []float32{-2, -1.5} {
		id := int64(i + 1)
		check(t, left.CreateEntity(solid.NewSyncedWalker(x, 0, 0, 0, 0, id)))
		mode := p.FreeDynamic
		if i == 0 {
			mode = p.Kinematic
		}
		d := p.DefaultBody(mode)
		d.Pose.Position.X = x
		body, err := world.CreateBody(d)
		check(t, err)
		shape, err := world.CreateShape(p.ShapeDesc{Kind: p.Sphere, Radius: .4})
		check(t, err)
		collider := p.DefaultCollider(body, shape)
		if i == 0 {
			collider.Roles = p.Roles{Sensor: true, Query: true}
		}
		_, err = world.CreateCollider(collider)
		check(t, err)
		check(t, left.AttachPhysics(id, body, golem.PhysicsAttachmentConfig{}))
	}
	check(t, left.SetAuthorityGroup(1, 2))
	ctx := startGame(t, s)
	waitOnWorker(t, ctx, left, func() bool { return observed[0].stay > 0 })
	waitOnWorker(t, ctx, peer, func() bool { return worlds[1].Metrics().Bodies == 2 })
	away := golem.TeleportTarget{Position: p.Vec3{X: 70}}
	home := golem.TeleportTarget{Position: p.Vec3{X: -2}}
	check(t, teleport(t, ctx, left, 1, away))
	waitOnWorker(t, ctx, far, func() bool { return observed[2].stay > 0 })
	var stays int
	onWorker(t, ctx, left, func() { stays = observed[0].stay })
	check(t, teleport(t, ctx, far, 1, home))
	waitOnWorker(t, ctx, left, func() bool { return observed[0].stay > stays })
	onWorker(t, ctx, left, func() {
		if err := left.RemoveAuthorityGroup(1); err != nil {
			t.Error(err)
		}
	})
	check(t, teleport(t, ctx, left, 1, away))
	for _, w := range []*golem.Worker{left, far} {
		waitOnWorker(t, ctx, w, func() bool { return observed[w.ID()].exit > 0 })
		onWorker(t, ctx, w, func() {
			want := 0
			if w == left {
				want = 1
			}
			if got := observed[w.ID()]; got.enter != want || got.exit != 1 {
				t.Errorf("Worker %d contact history: %+v", w.ID(), got)
			}
		})
	}
	check(t, teleport(t, ctx, far, 1, home))
	waitOnWorker(t, ctx, left, func() bool { return observed[0].enter == 2 })
	onWorker(t, ctx, left, func() { left.DeleteEntity(2) })
	waitOnWorker(t, ctx, left, func() bool { return observed[0].exit >= 2 })
	onWorker(t, ctx, left, func() {
		if got := observed[0]; got.enter != 2 || got.exit != 2 {
			t.Errorf("after deletion: %+v", got)
		}
	})
}
