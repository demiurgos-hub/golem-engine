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

type priorOverlap struct {
	i, k         int
	id           int64
	registered   bool
	pos          cp.Vector
	angle, depth float64
	geometry     shapeRecord
}

type priorPlacement struct {
	contacts   []priorOverlap
	sameEntity func(int64) bool
}

func (b *CpBackend) captureOverlaps(old []stagedBody, retiring map[*cp.Body]bool, observe func(int64)) []priorOverlap {
	var out []priorOverlap
	if b.circles.disabled {
		b.flushDirty()
	}
	for i, item := range old {
		for k, probe := range item.shapes {
			if probe.Sensor() {
				continue
			}
			check := func(other *cp.Shape, points *cp.ContactPointSet) {
				if retiring[other.Body()] || other.Sensor() || other.Filter.Reject(probe.Filter) {
					return
				}
				id, registered := b.placementOwner(other.Body())
				if !registered && other.Body().GetType() != cp.BODY_STATIC {
					return
				}
				depth := penetration(probe, other, points)
				if depth <= 0 {
					return
				}
				shape, err := captureShape(other, true)
				if err != nil {
					return
				}
				if registered && observe != nil {
					observe(id)
				}
				out = append(out, priorOverlap{i, k, id, registered, other.Body().Position(), other.Body().Angle(), depth, shape})
			}
			if b.circles.disabled {
				// A detached probe avoids mutating or filtering against the live
				// source body during the native broad phase query.
				probe = item.record.stage().shapes[k]
				b.space.ShapeQuery(probe, check)
			} else {
				for id, e := range b.entries {
					if id == item.record.id {
						continue
					}
					other := deferredRecord(id, e).stage().shapes[0]
					points := cp.ShapesCollide(probe, other)
					check(other, &points)
				}
			}
		}
	}
	return out
}

func (p *priorPlacement) permits(dst *CpBackend, i, k int, probe, other *cp.Shape, depth float64) bool {
	target, err := captureShape(other, true)
	if err != nil {
		return false
	}
	id, registered := dst.placementOwner(other.Body())
	if registered && p.sameEntity != nil && !p.sameEntity(id) {
		return false
	}
	for _, prior := range p.contacts {
		if prior.i != i || prior.k != k || prior.registered != registered || prior.id != id || depth > prior.depth {
			continue
		}
		if !registered && (other.Body().GetType() != cp.BODY_STATIC || prior.pos != other.Body().Position() || prior.angle != other.Body().Angle()) {
			continue
		}
		shape := prior.geometry
		if shape.radius == target.radius && shape.offset == target.offset && slices.Equal(shape.vertices, target.vertices) {
			return true
		}
	}
	return false
}

func (b *CpBackend) placementOwner(body *cp.Body) (int64, bool) {
	if !b.circles.disabled {
		id, ok := body.UserData.(int64)
		return id, ok
	}
	id, ok := b.owners[body]
	return id, ok
}
