package golem

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// Embedding the old interfaces hides all optional adapter methods.
type oldCollision struct{ collision.Backend }
type oldCollision3D struct{ collision3d.Backend }

type legacyMover struct {
	*recordingBackend2D
	blocked bool
	x       float64
}

func (b *legacyMover) LandingTest(int64) func(collision.Backend, float64, float64, float64) bool {
	return func(collision.Backend, float64, float64, float64) bool { return !b.blocked }
}

func (b *legacyMover) TeleportBody(_ int64, x, _ float64) { b.x = x }

func TestOrdinaryWorkerTeleportWithoutPlanarTransfer(t *testing.T) {
	s := NewServer(ServerConfig{})
	b := &legacyMover{recordingBackend2D: newRecordingBackend2D()}
	s.SetCollisionBackend(b)
	e := person(1, 0)
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	if err := <-s.Worker().Teleport(1, TeleportTarget{Position: p.Vec3{X: 5}}); err != nil {
		t.Fatal(err)
	}
	b.blocked = true
	if err := <-s.Worker().Teleport(1, TeleportTarget{}); err == nil {
		t.Fatal("ignored legacy placement check")
	}
	if b.x != 5 || e.x != 5 {
		t.Fatalf("backend x=%g, entity x=%g", b.x, e.x)
	}
}

func TestOrdinaryWorkerTeleportWithoutAssemblyBackend(t *testing.T) {
	s := NewServer(ServerConfig{})
	handle := p.BodyHandle{World: 1, Index: 1, Generation: 1}
	state := p.BodyState{Handle: handle, Owner: 1, Mode: p.FreeDynamic, Pose: p.Identity(), Anchor: p.Identity()}
	world := &physicsTestWorld{bodies: map[p.BodyHandle]p.BodyState{handle: state}}
	if err := s.SetPhysicsWorld(world); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateEntity(&navigationTestEntity{id: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachPhysics(1, handle, PhysicsAttachmentConfig{}); err != nil {
		t.Fatal(err)
	}
	target := TeleportTarget{Position: p.Vec3{X: 4, Y: 2, Z: 5}}
	if err := <-s.Worker().Teleport(1, target); err != nil {
		t.Fatal(err)
	}
	body, err := s.PhysicsBody(1)
	if err != nil || body.Handle != handle || body.Anchor.Position != target.Position {
		t.Fatalf("ordinary teleport replaced or misplaced body: %+v, %v", body, err)
	}
	world.placement = func(p.BodyHandle, p.Pose, float32) (bool, error) { return false, nil }
	if err := <-s.Worker().Teleport(1, TeleportTarget{}); err == nil {
		t.Fatal("obstructed placement was accepted")
	}
	if got, err := s.PhysicsBody(1); err != nil || got.Anchor != body.Anchor || got.Handle != handle {
		t.Fatalf("rejected teleport changed body: %+v, %v", got, err)
	}
}

func TestPartitionBackendValidation(t *testing.T) {
	for _, tc := range []struct {
		name, missing string
		set           func(*Worker)
	}{
		{"direct", "CaptureBody", func(w *Worker) { w.SetCollisionBackend(&oldCollision{}) }},
		{"layers", "CaptureBody", func(w *Worker) { w.SetCollisionLayers(collision.NewLayers().Bind(&oldCollision{})) }},
		{"3D", "ShapeFor", func(w *Worker) { w.Space(0).SetCollision3DBackend(&oldCollision3D{}) }},
		{"3D layers", "ShapeFor", func(w *Worker) {
			w.Space(0).SetCollisionLayers3D(collision3d.NewLayers().Bind(&oldCollision3D{}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.set(NewServer(ServerConfig{}).Worker())
			w := testWorkers(t)[1]
			tc.set(w)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := w.gateway.root.Run(ctx)
			if !errors.Is(err, p.ErrUnsupported) || !strings.Contains(err.Error(), "Worker 1") ||
				!strings.Contains(err.Error(), "oldCollision") || !strings.Contains(err.Error(), tc.missing) {
				t.Fatalf("unexpected startup result: %v", err)
			}
			if w.Tick() != 0 {
				t.Fatal("simulation started with unsupported backend")
			}
		})
	}
}

func TestPartitionBackendInstallation(t *testing.T) {
	w := testWorkers(t)[1]
	if err := w.SetPhysicsWorld(&physicsTestWorld{}); !errors.Is(err, p.ErrUnsupported) || w.physics != nil {
		t.Fatalf("installed incompatible physics world: %v", err)
	}
	current := collision3d.NewSimpleBackend()
	w.SetCollision3DBackend(current)
	if err := w.gateway.validateWorkers(); err != nil {
		t.Fatal(err)
	}
	w.life = lifecycleRunning
	defer func() {
		if msg := fmt.Sprint(recover()); !strings.Contains(msg, "Worker 1") || !strings.Contains(msg, "ShapeFor") {
			t.Fatalf("unexpected late install result: %s", msg)
		}
		if w.CollisionBackend3D() != current {
			t.Fatal("invalid backend replaced the running backend")
		}
	}()
	w.SetCollision3DBackend(&oldCollision3D{})
}
