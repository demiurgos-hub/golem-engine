package partition_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"time"

	solid "github.com/demiurgos-hub/golem-engine/examples/partition/world3d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	box "github.com/demiurgos-hub/golem-engine/golem/physics3d/box3d"
)

// Both terrain seeds previously exhausted the rotational interval budget
// after just one refused crossing, when the returned box started tumbling.
func TestBox3DRefusedMeshCrossing(t *testing.T) {
	for _, seed := range []int64{4, 13} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			s := newRegions(t, golem.ServerConfig{})
			a, b := s.Workers()[0], s.Workers()[1]
			cfg := p.DefaultConfig()
			cfg.TickRate = 50
			var world *box.World
			for _, w := range s.Workers() {
				solid.NewWorkerRuntime(w)
				local, err := box.New(cfg)
				check(t, err)
				check(t, w.SetPhysicsWorld(local))
				if w == a {
					world = local
				}
			}
			r := rand.New(rand.NewSource(seed))
			ground, err := world.CreateBody(p.DefaultBody(p.Static))
			check(t, err)
			terrain, err := world.CreateShape(borderMesh(r))
			check(t, err)
			_, err = world.CreateCollider(p.DefaultCollider(ground, terrain))
			check(t, err)
			d := p.DefaultBody(p.FreeDynamic)
			d.Owner = 1
			d.Pose.Position = p.Vec3{X: -1, Y: 1}
			body, err := world.CreateBody(d)
			check(t, err)
			shape, err := world.CreateShape(p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: .5, Y: .5, Z: .5}})
			check(t, err)
			_, err = world.CreateCollider(p.DefaultCollider(body, shape))
			check(t, err)
			check(t, a.CreateEntity(solid.NewSyncedWalker(-1, 1, 0, 0, 0, 1)))
			check(t, a.AttachPhysics(1, body, golem.PhysicsAttachmentConfig{}))
			b.AdmitTransfer(func(int64, golem.Point) error { return golem.ErrWorkerBusy })

			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			var ticks uint64
			var returns int
			a.OnTransferReturn(func(_ golem.Entity, _ golem.WorkerID, err error) {
				if !errors.Is(err, golem.ErrWorkerBusy) {
					t.Errorf("unexpected refusal: %v", err)
				}
				if _, err := world.Body(body); err != nil {
					t.Errorf("lost original body: %v", err)
				}
				returns++
			})
			a.OnTick(func(_ float64, w *golem.Worker) {
				ticks = w.Tick()
				if ticks == 150 {
					cancel()
					return
				}
				if ticks%50 != 0 {
					return
				}
				side := float32(r.Float64()*4 - 2)
				if err := w.QueuePhysicsCommand(func(v p.World) error {
					state, err := v.Body(body)
					if err != nil {
						return err
					}
					push := p.Vec3{X: 3, Z: side}
					if state.Pose.Position.X > 1 {
						push.X = -3
					}
					return v.SetVelocity(body, push, p.Vec3{})
				}); err != nil {
					t.Error(err)
				}
			})
			if err = s.Run(ctx); !errors.Is(err, context.Canceled) || ticks != 150 || returns == 0 {
				t.Fatalf("tick %d, %d returns: %v", ticks, returns, err)
			}
		})
	}
}

func borderMesh(r *rand.Rand) p.ShapeDesc {
	const n = 24
	ground := p.ShapeDesc{Kind: p.TriangleMesh}
	for i := range n + 1 {
		for j := range n + 1 {
			ground.Vertices = append(ground.Vertices, p.Vec3{
				X: float32(i-n/2)*1.5 + 1, Y: float32(r.Float64()) * .2, Z: float32(j-n/2) * 1.5,
			})
		}
	}
	for i := range n {
		for j := range n {
			a := uint32(i*(n+1) + j)
			ground.Indices = append(ground.Indices, a, a+1, a+n+1, a+n+1, a+1, a+n+2)
		}
	}
	return ground
}
