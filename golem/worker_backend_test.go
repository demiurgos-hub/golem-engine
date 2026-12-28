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
