package collisioncp

import (
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/jakecoffman/cp/v2"
)

type bodyImage struct {
	Shape                                   collision.Shape
	Layer, Mask                             uint32
	Trigger, Dynamic                        bool
	Mass, Moment, X, Y, VX, VY, Angle, Spin float64
}

// CaptureBody returns an immutable installer for a Chipmunk body. The caller
// must use it with a matching backend between simulation steps.
func (b *CpBackend) CaptureBody(id int64) (func(collision.Backend), bool) {
	e, ok := b.entries[id]
	if !ok {
		return nil, false
	}
	if e.circle != nil {
		b.materializeSpace()
		e = b.entries[id]
	}
	body := e.body
	x, v := body.Position(), body.Velocity()
	im := bodyImage{Shape: e.geometry, Layer: uint32(e.shape.Filter.Categories), Mask: uint32(e.shape.Filter.Mask), Trigger: e.trigger, Dynamic: e.dynamic, Mass: body.Mass(), Moment: body.Moment(), X: x.X, Y: x.Y, VX: v.X, VY: v.Y, Angle: body.Angle(), Spin: body.AngularVelocity()}
	return func(dest collision.Backend) { dest.(*CpBackend).restoreBody(id, im) }, true
}

func (b *CpBackend) restoreBody(id int64, s bodyImage) {
	e, ok := b.entries[id]
	if !ok || e.circle != nil || e.dynamic != s.Dynamic || e.geometry != s.Shape || e.trigger != s.Trigger || uint32(e.shape.Filter.Categories) != s.Layer || uint32(e.shape.Filter.Mask) != s.Mask {
		if ok {
			b.Remove(id)
		}
		if s.Dynamic {
			b.AddDynamic(id, s.Shape, s.Layer, s.Mask, s.Trigger, s.Mass, s.Moment, s.X, s.Y)
		} else {
			b.Add(id, s.Shape, s.Layer, s.Mask, s.Trigger)
			b.materializeSpace()
		}
		e = b.entries[id]
	}
	if e.body == nil {
		return
	}
	e.body.SetPosition(cp.Vector{X: s.X, Y: s.Y})
	e.body.SetVelocityVector(cp.Vector{X: s.VX, Y: s.VY})
	e.body.SetAngle(s.Angle)
	e.body.SetAngularVelocity(s.Spin)
	b.markDirty(e.shape)
}

// LandingTest captures a detached shape for testing a teleport against a
// destination space. No live body or backend crosses the boundary.
func (b *CpBackend) LandingTest(id int64) func(collision.Backend, float64, float64, float64) bool {
	b.materializeSpace()
	e, found := b.entries[id]
	if !found || e.trigger {
		return nil
	}
	angle, shape, filter := e.body.Angle(), e.geometry, e.shape.Filter
	return func(dest collision.Backend, x, y, tolerance float64) bool {
		d, ok := dest.(*CpBackend)
		if !ok {
			return false
		}
		d.flushDirty()
		body := construct(cp.NewKinematicBody)
		body.SetPosition(cp.Vector{X: x, Y: y})
		body.SetAngle(angle)
		var probe *cp.Shape
		switch v := shape.(type) {
		case collision.Circle:
			probe = cp.NewCircle(body, v.R, cp.Vector{})
		case collision.AABB:
			probe = cp.NewBox(body, v.W, v.H, 0)
		default:
			return false
		}
		probe.SetFilter(filter)
		clear := true
		d.space.ShapeQuery(probe, func(other *cp.Shape, points *cp.ContactPointSet) {
			if other.Sensor() || other == d.entries[id].shape {
				return
			}
			for i := 0; i < points.Count; i++ {
				if -points.Points[i].Distance > tolerance {
					clear = false
				}
			}
		})
		return clear
	}
}

// TeleportBody moves either body kind without resetting its velocity.
func (b *CpBackend) TeleportBody(id int64, x, y float64) {
	if e, ok := b.entries[id]; ok && e.dynamic {
		e.body.SetPosition(cp.Vector{X: x, Y: y})
		b.markDirty(e.shape)
		return
	}
	b.Update(id, x, y)
}
