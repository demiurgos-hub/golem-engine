package box3d

import (
	"math"
	"sort"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func (w *World) orderedActiveBodies() []p.BodyHandle {
	keys := make([]p.BodyHandle, 0, len(w.activeBodies))
	for key := range w.activeBodies {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Index < keys[j].Index })
	return keys
}

func geometryInBounds(s p.ShapeDesc, pose p.Pose) bool { return s.InBounds(pose) }
func (w *World) bodyInBounds(v *body, pose p.Pose) bool {
	if !pose.Valid() || !pose.Compose(v.desc.Anchor).Position.InBounds() {
		return false
	}
	// A body whose bounding sphere lies inside the envelope needs no exact check.
	if position, reach := pose.Position, w.bodyReach(v); abs32(position.X)+reach <= p.CoordinateLimit &&
		abs32(position.Y)+reach <= p.CoordinateLimit && abs32(position.Z)+reach <= p.CoordinateLimit {
		return true
	}
	for _, h := range v.colliders {
		c := w.colliderForHandle(h)
		if c.desc.Enabled && !geometryInBounds(w.shapeForHandle(c.desc.Shape).desc, pose.Compose(c.desc.LocalPose)) {
			return false
		}
	}
	return true
}

func abs32(v float32) float32 {
	if v < 0 {
		return -v
	}
	return v
}

// bodyReach returns a radius around the body origin that holds every enabled
// collider, or infinity when a collider's shape has no cheap bound.
func (w *World) bodyReach(v *body) float32 {
	if v.reachKnown {
		return v.reach
	}
	reach := float32(0)
	for _, h := range v.colliders {
		c := w.colliderForHandle(h)
		if !c.desc.Enabled {
			continue
		}
		s := w.shapeForHandle(c.desc.Shape).desc
		var radius float32
		switch s.Kind {
		case p.Sphere:
			radius = s.Radius
		case p.Capsule:
			radius = max(s.PointA.Length(), s.PointB.Length()) + s.Radius
		case p.Box:
			radius = s.HalfExtents.Length()
		default:
			radius = float32(math.Inf(1))
		}
		reach = max(reach, c.desc.LocalPose.Position.Length()+radius)
	}
	v.reach, v.reachKnown = reach, true
	return reach
}
