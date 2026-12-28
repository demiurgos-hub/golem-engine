package partition_test

import (
	"errors"
	"math"
	"slices"
	"testing"

	flat "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	solid "github.com/demiurgos-hub/golem-engine/examples/partition/world3d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/demiurgos-hub/golem-engine/golem/collision/cp"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	box "github.com/demiurgos-hub/golem-engine/golem/physics3d/box3d"
	native "github.com/jakecoffman/cp/v2"
)

// Both hinges belong to Worker 0, even though their pivots are just across
// the split. The same static body anchors two otherwise unrelated doors.
const pivotX = .25

func exerciseDoors(t *testing.T, s *golem.Server, rotating func() bool, projected func() bool) {
	t.Helper()
	owner, peer := s.Workers()[0], s.Workers()[1]
	gen := owner.AuthorityGeneration(1)
	for _, id := range []int64{1, 2} {
		if lead, ok := owner.AuthorityGroup(id); !ok || lead != id {
			t.Fatalf("shared ground joined door %d to %d", id, lead)
		}
	}
	ctx := startGame(t, s)
	waitOnWorker(t, ctx, owner, rotating)
	waitOnWorker(t, ctx, peer, func() bool {
		v, ok := peer.Replica(1)
		if !ok {
			return false
		}
		if v.Position != (golem.Point{X: pivotX}) || v.Elevation != 0 || v.Authority != owner.ID() || v.Generation != gen {
			t.Errorf("replicated hinge moved to %+v", v)
		}
		return projected()
	})
	if err := teleport(t, ctx, owner, 1, golem.TeleportTarget{Position: p.Vec3{X: 70}}); !errors.Is(err, golem.ErrAuthorityGroup) {
		t.Fatalf("detaching a fixed door: %v", err)
	}
	if gen == 0 || owner.AuthorityGeneration(1) != gen || owner.Stats().Transfers != 0 {
		t.Fatal("fixed authority moved")
	}
}

type door2D struct {
	*flat.SyncedWalker
	rotation p.Quat
}

// AuthorityRotation returns the last planar orientation.
func (d *door2D) AuthorityRotation() p.Quat { return d.rotation }

// SetAuthorityRotation records the solver's angle independently of the hinge position.
func (d *door2D) SetAuthorityRotation(q p.Quat) { d.rotation = q }

func TestChipmunkDoorAtSplit(t *testing.T) {
	s := newRegions(t, golem.ServerConfig{})
	for _, w := range s.Workers() {
		flat.NewWorkerRuntime(w)
		w.SetCollisionBackend(cp.New())
	}
	owner := s.Workers()[0]
	src := owner.CollisionBackend().(*cp.CpBackend)
	peer := s.Workers()[1].CollisionBackend().(*cp.CpBackend)
	var doors []*door2D
	for i, y := range []float32{0, 6} {
		id := int64(i + 1)
		door := &door2D{SyncedWalker: flat.NewSyncedWalker(pivotX, y, 0, 0, id), rotation: p.Identity().Rotation}
		doors = append(doors, door)
		check(t, owner.CreateEntity(door))
		src.AddDynamic(id, collision.AABB{W: 2, H: .25}, 1, 1, false, 2, 3, pivotX+1, float64(y))
		ground, body := src.Space().StaticBody, src.Body(id)
		_, err := src.AddJoint(ground, body, cp.JointDesc{Kind: cp.Pivot, GameplayPivot: true, AnchorA: native.Vector{X: pivotX, Y: float64(y)}, AnchorB: native.Vector{X: -1}})
		check(t, err)
		_, err = src.AddJoint(ground, body, cp.JointDesc{Kind: cp.Motor, Rate: 1})
		check(t, err)
	}
	visible := func(b *cp.CpBackend) bool {
		body := b.Body(1)
		if body == nil || math.Abs(body.Angle()) < .2 || math.Abs(body.Position().Y) < .1 {
			return false
		}
		pos := body.Position()
		if !slices.Contains(b.OverlapCircle(pos.X, pos.Y, .1, 1), int64(1)) {
			t.Error("missing rotating collision shape")
		}
		return true
	}
	exerciseDoors(t, s, func() bool {
		if !visible(src) {
			return false
		}
		x, y := doors[0].Position()
		angle := src.Body(1).Angle()
		if x != pivotX || y != 0 || doors[0].rotation.Z != float32(math.Sin(angle/2)) || doors[0].rotation.W != float32(math.Cos(angle/2)) {
			t.Errorf("pivot (%g,%g), angle %f, readback %+v", x, y, angle, doors[0].rotation)
		}
		if src.TryTeleportBody(1, 70, 0) == nil {
			t.Error("direct backend move detached hinge")
		}
		return true
	}, func() bool {
		if !visible(peer) {
			return false
		}
		if peer.Body(1).GetType() != native.BODY_KINEMATIC {
			t.Error("peer is simulating the door")
		}
		peer.Body(1).EachConstraint(func(*native.Constraint) { t.Error("replica owns constraint") })
		return true
	})
}

type door3D struct {
	*solid.SyncedWalker
	rotation p.Quat
}

// SetPhysicsRotation receives the solver's accepted anchor orientation.
func (d *door3D) SetPhysicsRotation(q p.Quat) { d.rotation = q }

func TestBox3DDoorAtSplit(t *testing.T) {
	s := newRegions(t, golem.ServerConfig{})
	worlds := boxRegions(t, s)
	owner := s.Workers()[0]
	src, peer := worlds[0], worlds[1]
	ground, err := src.CreateBody(p.DefaultBody(p.Static))
	check(t, err)
	shape, err := src.CreateShape(p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 1, Y: .125, Z: .25}})
	check(t, err)
	var doors []*door3D
	for i, y := range []float32{0, 6} {
		id := int64(i + 1)
		door := &door3D{SyncedWalker: solid.NewSyncedWalker(pivotX, y, 0, 0, 0, id)}
		doors = append(doors, door)
		check(t, owner.CreateEntity(door))
		d := p.DefaultBody(p.FreeDynamic)
		d.Pose.Position = p.Vec3{X: pivotX + 1, Y: y}
		d.Anchor.Position.X = -1
		h, err := src.CreateBody(d)
		check(t, err)
		_, err = src.CreateCollider(p.DefaultCollider(h, shape))
		check(t, err)
		j := p.JointDesc{Kind: p.Hinge, A: ground, B: h, FrameA: p.Identity(), FrameB: d.Anchor, Drive: true, Speed: 1, MaxTorque: 30}
		j.FrameA.Position = p.Vec3{X: pivotX, Y: y}
		_, err = src.CreateJoint(j)
		check(t, err)
		check(t, owner.AttachPhysics(id, h, golem.PhysicsAttachmentConfig{BindRotation: true}))
	}
	visible := func(b *box.World, mode p.MotionMode) bool {
		q := p.Query{Kind: p.Overlap, Shape: p.ShapeDesc{Kind: p.Sphere, Radius: 1.5}, Pose: p.Identity(), Filter: p.QueryFilter{Mask: 1}}
		q.Pose.Position.X = pivotX
		var hits [2]p.Hit
		result, err := b.Query(q, hits[:])
		if err != nil || result.Count != 1 || hits[0].Owner != 1 {
			t.Errorf("hinge overlap: %+v, %v", result, err)
			return true
		}
		state, err := b.Body(hits[0].Body)
		if err != nil || state.Mode != mode || state.Anchor.Position.Sub(q.Pose.Position).Length() > 1e-5 {
			t.Errorf("bad hinge pose %+v, %v", state, err)
		}
		return math.Abs(float64(state.Pose.Position.Y)) > .2
	}
	exerciseDoors(t, s, func() bool {
		if !visible(src, p.FreeDynamic) {
			return false
		}
		x, y, z := doors[0].Position3D()
		state, err := owner.PhysicsBody(1)
		if err != nil || x != pivotX || y != 0 || z != 0 || doors[0].rotation != state.Anchor.Rotation || doors[0].rotation == p.Identity().Rotation {
			t.Errorf("unexpected anchor readback (%g,%g,%g) %+v, %v", x, y, z, doors[0].rotation, err)
		}
		if err := owner.TeleportPhysics(1, p.Identity()); !errors.Is(err, golem.ErrAuthorityGroup) {
			t.Errorf("direct physics move: %v", err)
		}
		return true
	}, func() bool {
		if peer.Metrics().Joints != 0 {
			t.Error("peer owns hinge")
		}
		return visible(peer, p.Kinematic)
	})
}
