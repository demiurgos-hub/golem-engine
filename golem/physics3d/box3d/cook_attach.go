package box3d

import (
	"fmt"

	b "github.com/demiurgos-hub/box3d-go"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func (w *World) attachCookedGeometry(body *body, collider *collider, cooked *CookedShape, pose p.Pose) error {
	for _, leaf := range cooked.leaves {
		local := pose.Compose(leaf.pose)
		d := backendShapeDefinition(collider)
		var id b.ShapeID
		switch leaf.desc.Kind {
		case p.Sphere:
			sphere := nativeSphere(leaf, local)
			id = body.id.CreateSphereShape(&d, &sphere)
		case p.Capsule:
			capsule := nativeCapsule(leaf, local)
			id = body.id.CreateCapsuleShape(&d, &capsule)
		case p.Box, p.Convex:
			hull := leaf.hull
			if local != p.Identity() || leaf.desc.Scaled() {
				hull = b.CloneAndTransformHull(hull, bt(local), bv(leaf.desc.ScaleOrUnit()))
			}
			id = body.id.CreateHullShape(&d, hull)
		case p.TriangleMesh:
			mesh, scale := leaf.mesh, bv(leaf.desc.ScaleOrUnit())
			if local != p.Identity() {
				// MeshShape has no local rigid pose. A transformed instance must
				// cook transformed source vertices; sharing the untransformed BVH
				// would silently lose collider/compound local geometry.
				var err error
				mesh, err = cookMesh(leaf.desc.Unscaled(), local)
				if err != nil {
					return err
				}
				scale = b.Vec3One
			}
			id = body.id.CreateMeshShape(&d, mesh, scale)
		case p.HeightField:
			if local != p.Identity() {
				return fmt.Errorf("%w: native height fields have no collider-local pose", p.ErrUnsupported)
			}
			id = body.id.CreateHeightFieldShape(&d, leaf.height)
		default:
			return p.ErrUnsupported
		}
		collider.children[id] = uint32(len(collider.shapes))
		collider.shapes = append(collider.shapes, id)
	}
	return nil
}

func nativeSphere(leaf cookedLeaf, local p.Pose) b.Sphere {
	return b.Sphere{Center: bv(local.Position), Radius: leaf.desc.Radius}
}

func nativeCapsule(leaf cookedLeaf, local p.Pose) b.Capsule {
	return b.Capsule{Center1: bv(local.Transform(leaf.desc.PointA)), Center2: bv(local.Transform(leaf.desc.PointB)), Radius: leaf.desc.Radius}
}
