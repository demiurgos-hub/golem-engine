package collisioncp

import (
	"slices"

	cp "github.com/jakecoffman/cp/v2"
)

func penetration(probe, other *cp.Shape, points *cp.ContactPointSet) float64 {
	var depth float64
	for i := 0; i < points.Count; i++ {
		distance := points.Points[i].Distance
		// cp v2.4.0 flips the normal but not the points used for distance
		// when it swaps collision arguments.
		if probe.Order() > other.Order() {
			distance = -distance
		}
		depth = max(depth, -distance)
	}
	return depth
}

type priorPlacement struct {
	src        *CpBackend
	bodies     []bodyRecord
	sameEntity func(int64) bool
}

// An ordinary crossing keeps the same physical pose. Compare a blocking
// destination contact with that pose in the source space, using the original
// filter. Neither solver slop nor an unrelated overlap grants clearance.
func (p *priorPlacement) permits(dst *CpBackend, i, k int, probe, other *cp.Shape, depth float64) bool {
	src := p.src
	filter := p.bodies[i].shapes[k].filter
	target, err := captureShape(other, true)
	if err != nil {
		return false
	}
	matches := func(old *cp.Shape) bool {
		if old.Sensor() || old.Filter.Reject(filter) {
			return false
		}
		shape, err := captureShape(old, true)
		if err != nil || shape.radius != target.radius || shape.offset != target.offset || !slices.Equal(shape.vertices, target.vertices) {
			return false
		}
		points := cp.ShapesCollide(probe, old)
		return depth <= penetration(probe, old, &points)
	}
	id, registered := dst.owners[other.Body()]
	if !dst.circles.disabled {
		id, registered = other.Body().UserData.(int64)
	}
	if src.circles.disabled {
		src.flushDirty()
	}
	var found bool
	if registered {
		e, ok := src.entries[id]
		if !ok || p.sameEntity != nil && !p.sameEntity(id) {
			return false
		}
		if e.circle != nil {
			return matches(deferredRecord(id, e).stage().shapes[0])
		}
		e.body.EachShape(func(old *cp.Shape) { found = found || matches(old) })
	} else if other.Body().GetType() == cp.BODY_STATIC && src.circles.disabled {
		// Raw terrain has no entity ID. Match identical world fixtures at
		// the same transform, including gravity-induced resting contacts.
		src.space.BBQuery(probe.BB(), filter, func(old *cp.Shape, _ any) {
			body := old.Body()
			if body.GetType() == cp.BODY_STATIC && body.Position() == other.Body().Position() && body.Angle() == other.Body().Angle() {
				found = found || matches(old)
			}
		}, nil)
	}
	return found
}
