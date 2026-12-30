// Package world3d runs physical walkers with a separate Box3D world per Worker.
package world3d

import (
	"github.com/demiurgos-hub/golem-engine/examples/partition/world3d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	box "github.com/demiurgos-hub/golem-engine/golem/physics3d/box3d"
)

func body(world p.World, d p.BodyDesc, shape p.ShapeDesc) (p.BodyHandle, error) {
	sh, err := world.CreateShape(shape)
	if err != nil {
		return p.BodyHandle{}, err
	}
	h, err := world.CreateBody(d)
	if err != nil {
		return h, err
	}
	if _, err = world.CreateCollider(p.DefaultCollider(h, sh)); err != nil {
		return h, err
	}
	return h, world.Synchronize()
}

// Configure loads a floor on both Workers and a wall at x=12 only on the right.
func Configure(s *golem.Server, report func(error)) error {
	for _, w := range s.Workers() {
		rt := generated.NewWorkerRuntime(w)
		cfg := p.DefaultConfig()
		cfg.TickRate = 50
		world, err := box.New(cfg)
		if err != nil {
			return err
		}
		floor := p.DefaultBody(p.Static)
		floor.Pose.Position.Y = -1
		if w.ID() == 2 {
			floor.Pose.Position.X = 70
		}
		if _, err = body(world, floor, p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 30, Y: 1, Z: 20}}); err != nil {
			return err
		}
		if w.ID() == 1 {
			wall := p.DefaultBody(p.Static)
			wall.Pose.Position.X = 12
			if _, err = body(world, wall, p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 1, Y: 5, Z: 2}}); err != nil {
				return err
			}
		}
		if err = w.SetPhysicsWorld(world); err != nil {
			return err
		}
		w.OnConnect(func(sess *golem.Session) {
			x := float32(w.Region().Site.X)
			if w.ID() < 2 {
				x = float32(-2 + 4*w.ID())
			}
			e := generated.NewSyncedWalker(x, 1, 0, 0, uint32(sess.ID), sess.ID)
			if err := w.SpawnAvatar(sess, e, golem.AvatarOptions{FOIRadius: 10, FOIMargin: 1}); err != nil {
				report(err)
				return
			}
			d := p.DefaultBody(p.FreeDynamic)
			d.Owner = e.EntityID()
			d.Pose.Position = p.Vec3{X: x, Y: 1}
			d.GravityScale = 0
			h, err := body(world, d, p.ShapeDesc{Kind: p.Sphere, Radius: .3})
			if err == nil {
				err = w.AttachPhysics(e.EntityID(), h, golem.PhysicsAttachmentConfig{})
			}
			if err != nil {
				report(err)
			}
		})
		rt.Commands.OnWalk(func(_ int64, e *generated.SyncedWalker, cmd *generated.WalkCommand) {
			if !(cmd.Direction >= -1 && cmd.Direction <= 1) {
				return
			}
			state, err := w.PhysicsBody(e.EntityID())
			if err == nil {
				err = world.SetVelocity(state.Handle, p.Vec3{X: cmd.Direction * 4}, p.Vec3{})
			}
			if err != nil {
				report(err)
				return
			}
			e.SetSteps(e.Steps() + 1)
		})
		onError := func(_ *golem.Session, err error) { report(err) }
		rt.Commands.BindStreamHandler(onError)
		rt.Commands.BindReliableUnorderedHandler(onError)
	}
	return nil
}
