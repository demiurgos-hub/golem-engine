package golem

import (
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestRetireBeforeSettlement(t *testing.T) {
	for _, mode := range []string{"reverse", "replace", "replica"} {
		t.Run(mode, func(t *testing.T) {
			ws := scheduledWorkers(t, 2)
			a, b := ws[0], ws[1]
			detector := collision3d.NewSimpleBackend()
			a.SetCollision3DBackend(detector)
			b.SetCollision3DBackend(collision3d.NewSimpleBackend())
			e := person(1, 0)
			if err := a.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			detector.Add(1, collision3d.Sphere{R: 1}, 1, 1, false)
			result := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
			a.publishDepartures()
			if len(a.parked) != 1 {
				t.Fatal("missing parking")
			}
			if mode == "reverse" {
				b.drainArrivals(time.Second)
				if err := <-result; err != nil {
					t.Fatal(err)
				}
				for i := range 5 {
					src, dst, x := b, a, float32(0)
					if i%2 == 1 {
						src, dst, x = a, b, 100
					}
					done := src.Teleport(1, TeleportTarget{Position: p.Vec3{X: x}})
					src.publishDepartures()
					dst.drainArrivals(time.Second)
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
			} else {
				hold, release, done := make(chan *sample, 1), make(chan struct{}), make(chan struct{})
				b.OnArrival(func(e Entity, _ WorkerID) {
					if mode == "replace" {
						b.DeleteEntity(1)
						return
					} else {
						s, err := b.capture(e, b.AuthorityGeneration(1), nil)
						if err != nil {
							t.Error(err)
						}
						hold <- s
					}
					<-release
				})
				go func() { defer close(done); b.drainArrivals(time.Second) }()
				var s *sample
				if mode == "replace" {
					<-done
				} else {
					s = <-hold
				}
				if mode == "replace" {
					if err := a.CreateEntity(person(1, 0)); err != nil {
						t.Error(err)
					}
					detector.Add(1, collision3d.Sphere{R: 1}, 1, 1, false)
				} else if err := a.acceptSample(s, a.gateway.authority(1).revoked); err != nil {
					t.Error(err)
				}
				if len(a.parked) != 0 || mode == "replica" && a.departures[0].status() != claimed {
					t.Error("did not retire during callback")
				}
				close(release)
				<-done
				if err := <-result; err != nil {
					t.Fatal(err)
				}
			}
			a.settleEntities(false)
			b.settleEntities(false)
			if _, _, _, _, ok := detector.ShapeFor(1); !ok || len(a.parked)+len(b.parked)+len(a.parkedMember)+len(b.parkedMember) != 0 {
				t.Fatal("settlement removed live registration or leaked a park")
			}
		})
	}
}
