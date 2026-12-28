package golem

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

type planarFixture struct {
	*walkingEntity
	angle p.Quat
}

func (e *planarFixture) AuthorityRotation() p.Quat     { return e.angle }
func (e *planarFixture) SetAuthorityRotation(q p.Quat) { e.angle = q }
func (e *planarFixture) Collider() (collision.Shape, string, bool) {
	return collision.AABB{W: 4, H: .1}, "door", false
}

type planarTestBackend struct {
	*recordingBackend2D
	steps, updates, poses int
	origin                float64
	projectionErr         error
	group                 collision.Component
	move                  collision.Transfer
	trace                 string
	filter                collision.LayerFilter
}

func (b *planarTestBackend) WorkerComponent(int64) (collision.Component, error) { return b.group, nil }
func (b *planarTestBackend) WorkerPose(int64) (collision.Vec2, float64, bool, error) {
	b.poses++
	return collision.Vec2{X: -51}, math.Pi / 2, true, nil
}
func (b *planarTestBackend) ProjectBody(int64) (collision.Projection, error) {
	if b.projectionErr != nil {
		return nil, b.projectionErr
	}
	x := b.origin
	return func(dst collision.Backend, filter *collision.LayerFilter) error {
		d := dst.(*planarTestBackend)
		if d.projectionErr != nil {
			return d.projectionErr
		}
		d.origin = x
		if filter != nil {
			d.filter = *filter
		}
		return nil
	}, nil
}
func (b *planarTestBackend) PrepareTransfer(_ collision.Backend, m collision.Transfer) (collision.TransferStage, error) {
	b.move = m
	return collision.TransferStage{
		Validate: func() error { b.trace += "v"; return nil },
		Rollback: func() error { b.trace += "r"; return nil },
		Commit:   func() { b.trace += "c" },
		After:    func() { b.trace += "a" },
	}, nil
}
func (b *planarTestBackend) Step(float64) []collision.Contact          { b.steps++; return nil }
func (b *planarTestBackend) Update(_ int64, x, _ float64)              { b.updates++; b.origin = x }
func (b *planarTestBackend) ReadBack(fn func(int64, float64, float64)) { fn(1, -51, 0); fn(2, -52, 0) }

func planarWorkers(t *testing.T) (*Worker, *Worker, *planarTestBackend, *planarTestBackend, *planarFixture) {
	t.Helper()
	ws := testWorkers(t)
	a, z := ws[0], ws[1]
	src := &planarTestBackend{recordingBackend2D: newRecordingBackend2D(), group: collision.Component{IDs: []int64{1}, Jointed: true, Anchored: true}}
	dst := &planarTestBackend{recordingBackend2D: newRecordingBackend2D()}
	a.SetCollisionBackend(src)
	a.SetCollisionLayers(collision.NewLayers().Bind(src).Define("door", "wall").SetCollides("door", "wall"))
	z.SetCollisionBackend(dst)
	z.SetCollisionLayers(collision.NewLayers().Bind(dst).Define("wall", "door").SetCollides("door", "wall"))
	e := &planarFixture{walkingEntity: person(1, -51)}
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	return a, z, src, dst, e
}

func TestWorkerPlanarProjectionAndReadback(t *testing.T) {
	a, z, src, dst, e := planarWorkers(t)
	if err := a.CreateEntity(person(2, -52)); err != nil {
		t.Fatal(err)
	}
	a.stepCollision2D(.01)
	if src.poses != 1 || e.angle != planarRotation(math.Pi/2) {
		t.Fatal("orientation opt-in", src.poses, e.angle)
	}
	group, err := transfer2D.component(a, 1)
	if err != nil || !group.anchored || !group.jointed {
		t.Fatal(group, err)
	}
	pose, ok, err := transfer2D.pose(a, 1)
	if err != nil || !ok || pose.Position.X != -51 || pose.Rotation != e.angle {
		t.Fatal(pose, err)
	}
	src.origin = -49
	im, err := a.capturePhysical(e)
	if err != nil {
		t.Fatal(err)
	}
	src.origin = 10
	r := &replica{sample: &sample{ReplicaView: ReplicaView{ID: 1, Position: Point{X: -51}}, physical: im}}
	if err := z.reg.AddWithoutSpawn(r); err != nil {
		t.Fatal(err)
	}
	z.replicas[1] = r
	if err := z.correctBody(r); err != nil {
		t.Fatal(err)
	}
	z.stepCollision2D(.01)
	if dst.updates != 0 || dst.steps != 1 || dst.origin != -49 || dst.filter != (collision.LayerFilter{Layer: 2, Mask: 1}) || len(dst.added) != 0 {
		t.Fatal("replaced physical origin, layer or shape", dst)
	}
	dst.projectionErr = errors.New("optional projection failed")
	if err := z.correctBody(r); err != nil || len(dst.removed) != 1 || z.fault != nil {
		t.Fatal("stale proxy on rejection", err)
	}
	if _, ok := z.Replica(1); !ok {
		t.Fatal("lost network replica")
	}
	src.projectionErr = dst.projectionErr
	if im, err := a.capturePhysical(e); im != nil || err != nil {
		t.Fatal("failed optional projection stopped replication", im, err)
	}
}

func TestWorkerPlanarStage(t *testing.T) {
	a, z, src, dst, e := planarWorkers(t)
	z.replicas[1] = &replica{local: localBody{projectionBackend: dst}}
	tx := &workerTransfer{src: a, dst: z, teleport: true, placement: PhysicsPlacementPolicy{MaxPenetration: .125},
		transform: p.Pose{Rotation: planarRotation(math.Pi / 2), Position: p.Vec3{X: 1, Y: 2}},
		members:   []transferMember{{id: 1, entity: e, to: p.Pose{Position: p.Vec3{X: 11, Y: 22}}}, {id: 2, entity: person(2, -55)}}}
	stage, err := transfer2D.prepare(tx)
	if err != nil {
		t.Fatal(err)
	}
	m := src.move
	if len(m.Members) != 2 || !m.Members[0].ReplaceReplica || *m.Members[0].Filter != (collision.LayerFilter{Layer: 2, Mask: 1}) ||
		m.Members[0].Position != (collision.Vec2{X: 11, Y: 22}) || m.MaxPenetration != .125 || m.Angle != math.Pi/2 || m.Translation != (collision.Vec2{X: 1, Y: 2}) {
		t.Fatal(m)
	}
	if err := stage.rollback(); err != nil || src.trace != "r" {
		t.Fatal("rollback", err)
	}
	stage, err = transfer2D.prepare(tx)
	if err != nil {
		t.Fatal(err)
	}
	if err = stage.validate(); err != nil {
		t.Fatal(err)
	}
	stage.commit()
	stage.after()
	if src.trace != "rvca" {
		t.Fatal(src.trace)
	}
	z.SetCollisionLayers(collision.NewLayers().Bind(dst).Define("wall"))
	if _, err := transfer2D.prepare(tx); !errors.Is(err, p.ErrUnsupported) {
		t.Fatal("missing destination layer", err)
	}
}

type singleShapeAdapter struct{ *recordingBackend2D }

type projectionCleaner struct {
	*planarTestBackend
	cleaned int64
}

func (b *projectionCleaner) RemoveProjection(id int64) { b.cleaned = id }

func TestWorkerPlanarCleanupAfterReplacement(t *testing.T) {
	b := &projectionCleaner{planarTestBackend: &planarTestBackend{recordingBackend2D: newRecordingBackend2D()}}
	local := localBody{projectionBackend: b}
	local.removeProjection2D(19)
	if b.cleaned != 19 || len(b.removed) != 0 || local.projectionBackend != nil {
		t.Fatal("cleanup must let the adapter check the registration")
	}
}

func (*singleShapeAdapter) ShapeFor(int64) (collision.Shape, uint32, uint32, bool, bool) {
	return nil, 0, 0, false, false
}
func (*singleShapeAdapter) LandingTest(int64) func(collision.Backend, float64, float64, float64) bool {
	return nil
}

func TestWorkerPlanarLateInstallation(t *testing.T) {
	w, _, previous, _, _ := planarWorkers(t)
	legacy := &singleShapeAdapter{newRecordingBackend2D()}
	NewServer(ServerConfig{}).SetCollisionBackend(legacy)
	if err := w.validateBackend(legacy); !errors.Is(err, p.ErrUnsupported) || !strings.Contains(err.Error(), "PrepareTransfer") {
		t.Fatal(err)
	}
	w.life = lifecycleRunning
	defer func() {
		msg := fmt.Sprint(recover())
		if !strings.Contains(msg, "PrepareTransfer") || w.CollisionBackend() != previous {
			t.Fatal("unsafe late installation", msg)
		}
	}()
	w.SetCollisionBackend(legacy)
}
