package partition_test

import (
	"context"
	"errors"
	"testing"
	"time"

	flat "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	solid "github.com/demiurgos-hub/golem-engine/examples/partition/world3d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/demiurgos-hub/golem-engine/golem/collision/cp"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	box "github.com/demiurgos-hub/golem-engine/golem/physics3d/box3d"
)

// Two overlapping bodies stay on opposite sides of the border. Each
// independent solver must see the other body without running its game logic.
func TestReplicaContacts(t *testing.T) {
	for _, dim := range []string{"2d", "3d"} {
		t.Run(dim, func(t *testing.T) {
			s, err := golem.NewPartitionedServer(golem.ServerConfig{CellSize: 2, TickRate: 50}, golem.PartitionConfig{
				Bounds: golem.Bounds{Min: golem.Point{X: -5, Y: -5}, Max: golem.Point{X: 5, Y: 5}},
				Sites:  []golem.Point{{X: -2}, {X: 2}}, WorkerFOI: 2})
			if err != nil {
				t.Fatal(err)
			}
			hits := make(chan golem.WorkerID, 2)
			for i, w := range s.Workers() {
				id := int64(i + 1)
				remote := 3 - id
				x := float32(i)*.4 - .2
				sent := false
				observe := func() {
					if sent {
						return
					}
					if _, ok := w.Replica(remote); !ok {
						t.Error("contact without replica")
					}
					if _, ok := w.Get(remote); ok {
						t.Error("prediction exposed as an authority")
					}
					if _, ok := w.Get(id); !ok {
						t.Error("missing local entity")
					}
					sent = true
					hits <- w.ID()
				}
				if dim == "2d" {
					flat.NewWorkerRuntime(w)
					b := cp.New()
					w.SetCollisionBackend(b)
					if err = w.CreateEntity(flat.NewSyncedWalker(x, 0, 0, 0, id)); err != nil {
						t.Fatal(err)
					}
					b.AddDynamic(id, collision.Circle{R: .3}, 1, 1, false, 1, 1, float64(x), 0)
					w.OnContact(func(contacts []golem.CollisionContact) {
						if len(contacts) > 0 {
							observe()
						}
					})
				} else {
					solid.NewWorkerRuntime(w)
					cfg := p.DefaultConfig()
					cfg.TickRate = 50
					b, err := box.New(cfg)
					if err != nil {
						t.Fatal(err)
					}
					if err = w.SetPhysicsWorld(b); err != nil {
						t.Fatal(err)
					}
					if err = w.CreateEntity(solid.NewSyncedWalker(x, 0, 0, 0, 0, id)); err != nil {
						t.Fatal(err)
					}
					shape, err := b.CreateShape(p.ShapeDesc{Kind: p.Sphere, Radius: .3})
					if err != nil {
						t.Fatal(err)
					}
					d := p.DefaultBody(p.FreeDynamic)
					d.Owner = id
					d.Pose.Position.X = x
					d.GravityScale = 0
					h, err := b.CreateBody(d)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = b.CreateCollider(p.DefaultCollider(h, shape)); err != nil {
						t.Fatal(err)
					}
					if err = w.AttachPhysics(id, h, golem.PhysicsAttachmentConfig{}); err != nil {
						t.Fatal(err)
					}
					if err = w.OnPhysicsContact(func(events []p.ContactEvent) {
						for _, event := range events {
							if event.Phase == p.Enter {
								observe()
							}
						}
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			done := make(chan error, 1)
			go func() { done <- s.Run(ctx) }()
			defer func() {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			}()
			for range 2 {
				select {
				case <-hits:
				case <-ctx.Done():
					t.Fatal("missing contact")
				}
			}
		})
	}
}
