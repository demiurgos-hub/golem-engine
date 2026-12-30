package partition_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	flat "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	solid "github.com/demiurgos-hub/golem-engine/examples/partition/world3d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/demiurgos-hub/golem-engine/golem/collision/cp"
	resolv "github.com/demiurgos-hub/golem-engine/golem/collision/resolv"
	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// The first destination holds its arrival callback through the source's
// settlement phase. A second offer's rejection then releases it, letting the
// reverse trip reach the same drain before the original ticket can settle.
func TestReversalBeforeSettlement(t *testing.T) {
	for _, backend := range []string{"cp", "resolv", "simple", "box"} {
		t.Run(backend, func(t *testing.T) {
			s := newRegions(t, golem.ServerConfig{})
			ws := s.Workers()
			a, b, c := ws[0], ws[1], ws[2]
			var verify func()
			var query func()
			switch backend {
			case "cp", "resolv":
				for _, w := range ws {
					flat.NewWorkerRuntime(w)
					if backend == "cp" {
						w.SetCollisionBackend(cp.New())
					} else {
						w.SetCollisionBackend(resolv.New())
					}
				}
				check(t, a.CreateEntity(flat.NewSyncedWalker(-10, 0, 0, 0, 1)))
				check(t, a.CreateEntity(flat.NewSyncedWalker(-20, 0, 0, 0, 99)))
				d := a.CollisionBackend()
				d.Add(1, collision.Circle{R: .3}, 1, 1, false)
				d.Update(1, -10, 0)
				verify = func() {
					if !slices.Contains(d.(interface {
						OverlapCircle(float64, float64, float64, uint32) []int64
					}).OverlapCircle(-10, 0, .1, 1), int64(1)) {
						t.Error("missing returned shape")
					}
				}
			case "simple", "box":
				if backend == "box" {
					worlds := boxRegions(t, s)
					w := worlds[0]
					shape, err := w.CreateShape(p.ShapeDesc{Kind: p.Sphere, Radius: .3})
					check(t, err)
					d := p.DefaultBody(p.FreeDynamic)
					d.Pose.Position.X = -10
					h, err := w.CreateBody(d)
					check(t, err)
					_, err = w.CreateCollider(p.DefaultCollider(h, shape))
					check(t, err)
					check(t, w.Synchronize())
					check(t, a.CreateEntity(solid.NewSyncedWalker(-10, 0, 0, 0, 0, 1)))
					check(t, a.AttachPhysics(1, h, golem.PhysicsAttachmentConfig{}))
					query = func() {
						q := p.Query{Kind: p.Ray, Pose: p.Identity(), Translation: p.Vec3{X: 3}, Filter: p.QueryFilter{Mask: ^uint64(0)}}
						q.Pose.Position.X = -11
						if hit, err := w.Query(q, nil); err != nil || hit.Total != 1 {
							t.Error("ray after migration", hit, err)
						}
						q.Kind = p.Overlap
						q.Pose.Position.X = -10
						q.Translation = p.Vec3{}
						q.Shape = p.ShapeDesc{Kind: p.Sphere, Radius: .1}
						if hit, err := w.Query(q, nil); err != nil || hit.Total != 1 {
							t.Error("overlap after migration", hit, err)
						}
					}
					verify = func() {
						query()
						if m := w.Metrics(); m.Bodies != 1 || m.Colliders != 1 || m.Shapes != 2 {
							t.Errorf("original application shape or returned assembly lost: %+v", m)
						}
					}
				} else {
					var d *collision3d.SimpleBackend
					for _, w := range ws {
						solid.NewWorkerRuntime(w)
						detector := collision3d.NewSimpleBackend()
						w.SetCollision3DBackend(detector)
						if w == a {
							d = detector
						}
					}
					check(t, a.CreateEntity(solid.NewSyncedWalker(-10, 0, 0, 0, 0, 1)))

					d.Add(1, collision3d.Sphere{R: .3}, 1, 1, false)
					d.Update(1, -10, 0, 0)
					verify = func() {
						if _, _, _, _, ok := d.ShapeFor(1); !ok {
							t.Error("old settlement removed returned detector")
						}
					}
				}
				check(t, a.CreateEntity(solid.NewSyncedWalker(-20, 0, 0, 0, 0, 99)))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			release, published, entered, refused := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			arrived, verified := false, false
			a.OnTick(func(_ float64, w *golem.Worker) {
				if w.Tick() == 1 {
					w.Teleport(1, golem.TeleportTarget{Position: p.Vec3{X: 10}})
					w.Teleport(99, golem.TeleportTarget{Position: p.Vec3{X: 70}})
				}
			})
			rejecting := false
			c.AdmitTransfer(func(int64, golem.Point) error { rejecting = true; return golem.ErrWorkerBusy })
			c.OnTickEnd(func(uint64, time.Duration) {
				if rejecting {
					close(refused)
					rejecting = false
				}
			})
			reverse := false
			b.OnArrival(func(e golem.Entity, _ golem.WorkerID) {
				if e.EntityID() != 1 {
					return
				}
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return
				}
				reverse = true
				if err := b.TeleportOnTick(1, golem.TeleportTarget{Position: p.Vec3{X: -10}}, func(w *golem.Worker, _ golem.Entity, err error) {
					if err != nil || w != a || w.Tick() != 2 {
						t.Error("late or rejected reversal", w.ID(), w.Tick(), err)
					}
				}); err != nil {
					t.Error(err)
				}
			})
			b.OnTickEnd(func(uint64, time.Duration) {
				if reverse {
					close(published)
					reverse = false
				}
			})
			a.OnTransferReturn(func(e golem.Entity, _ golem.WorkerID, err error) {
				if e.EntityID() != 99 || err != golem.ErrWorkerBusy {
					t.Error("unexpected return", err)
					return
				}
				if query != nil {
					query()
				}
				close(release)
				select {
				case <-published:
				case <-ctx.Done():
				}
			})
			a.OnArrival(func(e golem.Entity, _ golem.WorkerID) { arrived = true; verify() })
			a.OnTickEnd(func(tick uint64, _ time.Duration) {
				if tick == 1 {
					if query != nil {
						query()
					}
					for _, signal := range []chan struct{}{entered, refused} {
						select {
						case <-signal:
						case <-ctx.Done():
							return
						}
					}
				}
				if tick == 4 {
					verify()
					verified = true
					cancel()
				}
			})
			if err := s.Run(ctx); !errors.Is(err, context.Canceled) || !verified || !arrived {
				t.Fatal("incomplete reversal", err, arrived, verified)
			}
		})
	}
}
