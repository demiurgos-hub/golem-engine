package golem

import (
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
)

type arrivingCollider struct{ navigationTestEntity }

func (*arrivingCollider) Collider3D() (CollisionShape3D, string, bool) {
	return collision3d.Sphere{R: .5}, "actor", false
}

func TestWorkerDetectorFirstRegistration(t *testing.T) {
	ws := testWorkers(t)
	src, dst := ws[0], ws[1]
	b := collision3d.NewSimpleBackend()
	dst.SetCollision3DBackend(b)
	dst.SetCollisionLayers3D(NewCollisionLayers3D().Bind(b).Define("actor").SetCollides("actor", "actor"))
	e := &arrivingCollider{}
	e.id = 1
	e.SetPosition3D(-51, 0, 0)
	if err := src.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	e.SetPosition3D(-49, 0, 0)
	driveWorker(t, src)
	driveWorker(t, dst)
	shape, layer, mask, trigger, ok := b.ShapeFor(e.id)
	if !ok || shape != (collision3d.Sphere{R: .5}) || trigger || layer&mask == 0 || dst.AuthorityGeneration(e.id) == 0 {
		t.Fatalf("missing destination collider: %v %v %v %v", shape, layer, mask, trigger)
	}
}

func TestWorkerDetectorRetainsOnlyExistingOverlaps(t *testing.T) {
	a, b := collision3d.NewSimpleBackend(), collision3d.NewSimpleBackend()
	shape := collision3d.Sphere{R: .5}
	for _, backend := range []*collision3d.SimpleBackend{a, b} {
		backend.Add(1, shape, 1, 1, false)
		backend.Add(2, shape, 1, 1, false)
	}
	pos := collision3d.Vec3{X: .25}
	ids := map[int64]bool{1: true}
	prior := a.CaptureOverlaps(1, pos)
	if !b.CanTransfer(prior, 1, shape, 1, 1, pos, ids, nil) || b.CanPlace(shape, 1, 1, pos, 0, ids) {
		t.Fatal("an existing overlap should permit crossing, but block teleportation")
	}
	if b.CanTransfer(prior, 1, shape, 1, 1, pos, ids, func(int64) bool { return false }) {
		t.Fatal("an ID reused for a different lifetime inherited the overlap")
	}
	b.Update(2, .125, 0, 0)
	if b.CanTransfer(prior, 1, shape, 1, 1, pos, ids, nil) {
		t.Fatal("a deeper overlap did not block placement")
	}
	b.Update(2, 0, 0, 0)
	b.Add(3, shape, 1, 1, false)
	if b.CanTransfer(prior, 1, shape, 1, 1, pos, ids, nil) {
		t.Fatal("new external obstruction did not block placement")
	}
}
