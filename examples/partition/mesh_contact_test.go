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

func gravityRegions(t *testing.T, s *golem.Server, source *golem.Worker) *box.World {
	t.Helper()
	cfg := p.DefaultConfig()
	cfg.TickRate = 50
	var world *box.World
	for _, w := range s.Workers() {
		solid.NewWorkerRuntime(w)
		local, err := box.New(cfg)
		check(t, err)
		check(t, w.SetPhysicsWorld(local))
		if w == source {
			world = local
		}
	}
	return world
}

// Both terrain seeds previously exhausted the rotational interval budget
// after just one refused crossing, when the returned box started tumbling.
func TestBox3DRefusedMeshCrossing(t *testing.T) {
	for _, seed := range []int64{4, 13} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			s := newRegions(t, golem.ServerConfig{})
			a, b := s.Workers()[0], s.Workers()[1]
			world := gravityRegions(t, s, a)
			r := rand.New(rand.NewSource(seed))
			ground, err := world.CreateBody(p.DefaultBody(p.Static))
			check(t, err)
			terrain, err := world.CreateShape(borderMesh(r, 24, 1, .2))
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

func TestBox3DTransferOnRotatingPlatform(t *testing.T) {
	speed := float32(1.9107636)
	testPlatformTransfer(t, platformScene{
		platform: p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 5, Y: 1, Z: 5}},
		offsetY:  -1,
		cargo:    p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: .5, Y: .5, Z: .5}},
		start:    p.Vec3{X: .41864115, Y: .8},
		linear:   p.Vec3{X: speed, Y: .2 * speed},
		angular:  p.Vec3{X: .1 * speed, Y: speed, Z: .1 * speed},
	})
}

func TestBox3DTransferOnSlidingMesh(t *testing.T) {
	// This triangle edge previously stopped the server on tick 63.
	r := rand.New(rand.NewSource(8))
	testPlatformTransfer(t, platformScene{
		platform: borderMesh(r, 8, 0, .1),
		cargo:    p.ShapeDesc{Kind: p.Capsule, PointA: p.Vec3{X: -.5}, PointB: p.Vec3{X: .5}, Radius: .3},
		start:    p.Vec3{X: r.Float32()*2 + .5, Y: .45, Z: r.Float32()*4 - 2},
		linear:   p.Vec3{X: 6 * (r.Float32() + .5), Z: 6 * (r.Float32() - .5)},
	})
}

type platformScene struct {
	platform, cargo        p.ShapeDesc
	offsetY                float32
	start, linear, angular p.Vec3
}

// Hold the destination inside admission for 25 source ticks. The platform
// must keep moving beneath the parked body regardless of the eventual result.
func testPlatformTransfer(t *testing.T, scene platformScene) {
	t.Helper()
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("refuse=%t", refuse), func(t *testing.T) {
			s := newRegions(t, golem.ServerConfig{})
			src, dst := s.Workers()[1], s.Workers()[2]
			world := gravityRegions(t, s, src)
			deck, err := world.CreateBody(p.DefaultBody(p.Kinematic))
			check(t, err)
			shape, err := world.CreateShape(scene.platform)
			check(t, err)
			c := p.DefaultCollider(deck, shape)
			c.LocalPose.Position.Y = scene.offsetY
			_, err = world.CreateCollider(c)
			check(t, err)
			d := p.DefaultBody(p.FreeDynamic)
			d.Owner = 1
			d.Pose.Position = scene.start
			body, err := world.CreateBody(d)
			check(t, err)
			shape, err = world.CreateShape(scene.cargo)
			check(t, err)
			_, err = world.CreateCollider(p.DefaultCollider(body, shape))
			check(t, err)
			check(t, src.CreateEntity(solid.NewSyncedWalker(scene.start.X, scene.start.Y, scene.start.Z, 0, 0, 1)))
			check(t, src.AttachPhysics(1, body, golem.PhysicsAttachmentConfig{}))

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			wantOwner, wantErr := dst, error(nil)
			if refuse {
				wantOwner, wantErr = src, golem.ErrWorkerBusy
			}
			release := make(chan struct{})
			dst.AdmitTransfer(func(_ int64, _ golem.Point) error {
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				return wantErr
			})
			done := func(owner *golem.Worker, e golem.Entity, err error) {
				if e == nil || owner != wantOwner || !errors.Is(err, wantErr) {
					t.Errorf("unexpected transfer result on Worker %d: %v", owner.ID(), err)
				}
				cancel()
			}
			src.OnTick(func(_ float64, w *golem.Worker) {
				switch w.Tick() {
				case 60:
					if err := w.QueuePhysicsCommand(func(v p.World) error {
						return v.SetVelocity(deck, scene.linear, scene.angular)
					}); err != nil {
						t.Error(err)
					}
				case 61:
					target := golem.TeleportTarget{Position: p.Vec3{X: 70, Y: 1}}
					if err := w.TeleportOnTick(1, target, done); err != nil {
						t.Error(err)
						cancel()
					}
				}
			})
			parked := 0
			src.OnTickEnd(func(tick uint64, _ time.Duration) {
				if tick > 61 && tick <= 86 {
					if _, err := world.Body(body); errors.Is(err, p.ErrStale) {
						parked++
					}
				}
				if tick == 86 {
					close(release)
				}
			})
			if err = s.Run(ctx); !errors.Is(err, context.Canceled) || parked != 25 {
				t.Fatalf("parked for %d ticks: %v", parked, err)
			}
		})
	}
}

func borderMesh(r *rand.Rand, n int, offsetX, height float32) p.ShapeDesc {
	ground := p.ShapeDesc{Kind: p.TriangleMesh}
	for i := range n + 1 {
		for j := range n + 1 {
			ground.Vertices = append(ground.Vertices, p.Vec3{
				X: float32(i-n/2)*1.5 + offsetX, Y: r.Float32() * height, Z: float32(j-n/2) * 1.5,
			})
		}
	}
	for i := range n {
		for j := range n {
			a := uint32(i*(n+1) + j)
			next := a + uint32(n+1)
			ground.Indices = append(ground.Indices, a, a+1, next, next, a+1, next+1)
		}
	}
	return ground
}
