package collisioncp

import (
	"errors"
	"math"
	"reflect"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/jakecoffman/cp/v2"
)

// Records own their data. Native references live only in the short-lived
// staging and remapping tables, never in transfer or replica images.
type shapeRecord struct {
	filter                       cp.ShapeFilter
	sensor                       bool
	collisionType                cp.CollisionType
	mass                         cp.ShapeMassInfo
	friction, elasticity, radius float64
	surface, offset              cp.Vector
	// Zero vertices is a circle, two a segment, otherwise a convex polygon.
	vertices []cp.Vector
}

type bodyRecord struct {
	id                                                   int64
	geometry                                             collision.Shape
	primary                                              int
	shapes                                               []shapeRecord
	teleported                                           bool
	dynamic, sleeping                                    bool
	island                                               int
	mass, moment, angle, spin, torque, idle, angularBias float64
	position, velocity, force, bias                      cp.Vector
}

func captureShape(s *cp.Shape, projection bool) (shapeRecord, error) {
	var r shapeRecord
	bad := errors.New("collisioncp: nonportable shape state")
	surface := nativeField[cp.Vector](s, "surfaceV")
	if surface == nil || !projection && s.UserData != nil {
		return r, bad
	}
	r = shapeRecord{sensor: s.Sensor(), filter: s.Filter, collisionType: s.CollisionType(), mass: *s.MassInfo(),
		friction: s.Friction(), elasticity: s.Elasticity(), surface: *surface}
	switch g := s.Class.(type) {
	case *cp.Circle:
		if g == nil || g.Shape != s {
			return r, bad
		}
		r.radius = g.Radius()
		r.offset = s.CenterOfGravity()
		if r.radius <= 0 {
			return r, bad
		}
	case *cp.PolyShape:
		if g == nil || g.Shape != s || g.Count() < 3 {
			return r, bad
		}
		r.radius = g.Radius()
		r.vertices = make([]cp.Vector, g.Count())
		for i := range r.vertices {
			r.vertices[i] = g.Vert(i)
		}
	case *cp.Segment:
		if g == nil || g.Shape != s || g.A() == g.B() {
			return r, bad
		}
		r.radius = g.Radius()
		r.vertices = []cp.Vector{g.A(), g.B()}
	default:
		return r, bad
	}
	for _, v := range r.vertices {
		if !finite(v.X, v.Y) {
			return r, bad
		}
	}
	c := s.CenterOfGravity()
	if !finite(c.X, c.Y, s.Mass(), r.radius, r.friction, r.elasticity, r.surface.X, r.surface.Y) ||
		r.radius < 0 || r.friction < 0 || r.elasticity < 0 || s.Mass() < 0 {
		return r, bad
	}
	return r, nil
}

func (r shapeRecord) build(body *cp.Body) *cp.Shape {
	var s *cp.Shape
	switch len(r.vertices) {
	case 0:
		s = cp.NewCircle(body, r.radius, r.offset)
	case 2:
		s = cp.NewSegment(body, r.vertices[0], r.vertices[1], r.radius)
	default:
		s = cp.NewPolyShapeRaw(body, len(r.vertices), r.vertices, r.radius)
	}
	*s.MassInfo() = r.mass
	s.SetFilter(r.filter)
	s.SetSensor(r.sensor)
	s.SetFriction(r.friction)
	s.SetElasticity(r.elasticity)
	s.SetSurfaceV(r.surface)
	s.SetCollisionType(r.collisionType)
	return s
}

func deferredRecord(id int64, e bodyEntry) bodyRecord {
	c := e.circle
	return bodyRecord{id: id, geometry: collision.Circle{R: c.radius}, position: cp.Vector{X: c.x, Y: c.y},
		shapes: []shapeRecord{{radius: c.radius, filter: c.filter, sensor: e.trigger, mass: *cp.CircleShapeMassInfo(0, c.radius, cp.Vector{})}}}
}

func (b *CpBackend) record(body *cp.Body, projection bool) (bodyRecord, []*cp.Shape, error) {
	var r bodyRecord
	bad := errors.New("collisioncp: stale body or nonportable native state")
	if !b.space.ContainsBody(body) || body.GetType() == cp.BODY_STATIC {
		return r, nil, bad
	}
	if !projection {
		if err := checkIntegration(body); err != nil {
			return r, nil, err
		}
		r.idle, r.sleeping = body.IdleTime(), body.IsSleeping()
		r.bias = *nativeField[cp.Vector](body, "v_bias")
		r.angularBias = *nativeField[float64](body, "w_bias")
	}
	r.dynamic = body.GetType() == cp.BODY_DYNAMIC
	r.mass, r.moment = body.Mass(), body.Moment()
	r.angle, r.spin, r.torque = body.Angle(), body.AngularVelocity(), body.Torque()
	r.position, r.velocity, r.force = body.Position(), body.Velocity(), body.Force()
	if r.dynamic && (!finite(r.mass) || r.mass <= 0 || !(r.moment > 0)) ||
		!finite(r.angle, r.spin, r.torque, r.position.X, r.position.Y, r.velocity.X, r.velocity.Y, r.force.X, r.force.Y, r.idle, r.bias.X, r.bias.Y, r.angularBias) {
		return r, nil, bad
	}
	var primary *cp.Shape
	if owner, registered := b.owners[body]; registered || body.UserData != nil {
		id, ok := body.UserData.(int64)
		e := b.entries[id]
		if !registered || !ok || owner != id || e.body != body || e.dynamic != r.dynamic {
			return r, nil, bad
		}
		r.teleported = !projection && e.teleported
		r.id, r.geometry, primary = id, e.geometry, e.shape
	}
	r.primary = -1
	var shapes []*cp.Shape
	var err error
	body.EachShape(func(s *cp.Shape) {
		if err != nil {
			return
		}
		if s.Body() != body || s.Space() != b.space {
			err = bad
			return
		}
		if s == primary {
			r.primary = len(shapes)
		}
		var shape shapeRecord
		if shape, err = captureShape(s, projection); err == nil {
			shapes = append(shapes, s)
			r.shapes = append(r.shapes, shape)
		}
	})
	if primary != nil && r.primary < 0 {
		return r, nil, bad
	}
	return r, shapes, err
}

func (r *bodyRecord) transform(move collision.Transfer, m collision.TransferMember) error {
	if m.Filter != nil && r.primary >= 0 {
		f := &r.shapes[r.primary].filter
		f.Categories, f.Mask = uint(m.Filter.Layer), uint(m.Filter.Mask)
	}
	if !move.Teleport {
		return nil
	}
	r.teleported = false // Worker placement publishes its own reset.
	s, c := math.Sincos(move.Angle)
	rotate := func(v cp.Vector) cp.Vector { return cp.Vector{X: c*v.X - s*v.Y, Y: s*v.X + c*v.Y} }
	if r.primary >= 0 {
		r.position = cp.Vector(m.Position)
	} else {
		r.position = rotate(r.position).Add(cp.Vector(move.Translation))
	}
	r.angle += move.Angle
	r.velocity, r.force, r.bias = rotate(r.velocity), rotate(r.force), rotate(r.bias)
	for i := range r.shapes {
		v := rotate(r.shapes[i].surface)
		if !finite(v.X, v.Y) {
			return errors.New("collisioncp: invalid transformed surface velocity")
		}
		r.shapes[i].surface = v
	}
	if !finite(r.position.X, r.position.Y, r.angle, r.velocity.X, r.velocity.Y, r.force.X, r.force.Y, r.bias.X, r.bias.Y) {
		return errors.New("collisioncp: invalid transformed motion")
	}
	return nil
}

type stagedBody struct {
	body   *cp.Body
	shapes []*cp.Shape
	record bodyRecord
}

func (r bodyRecord) stage() stagedBody {
	var body *cp.Body
	if r.dynamic {
		body = construct(func() *cp.Body { return cp.NewBody(r.mass, r.moment) })
	} else {
		body = construct(cp.NewKinematicBody)
	}
	if r.primary >= 0 {
		body.UserData = r.id
	}
	r.applyMotion(body)
	next := stagedBody{body: body, record: r}
	for _, s := range r.shapes {
		shape := s.build(body)
		shape.CacheBB()
		next.shapes = append(next.shapes, shape)
	}
	return next
}

func (r bodyRecord) applyMotion(body *cp.Body) {
	if r.dynamic {
		body.SetMass(r.mass)
		body.SetMoment(r.moment)
	}
	body.SetAngle(r.angle)
	body.SetPosition(r.position)
	body.SetVelocityVector(r.velocity)
	body.SetAngularVelocity(r.spin)
	body.SetForce(r.force)
	body.SetTorque(r.torque)
}

func (b *CpBackend) installBody(next stagedBody, proxy bool) {
	r := next.record
	b.space.AddBody(next.body)
	for _, s := range next.shapes {
		b.space.AddShape(s)
		b.markDirty(s)
	}
	// Shape mass may have recomputed body inertia during registration.
	r.applyMotion(next.body)
	if r.primary >= 0 {
		s := next.shapes[r.primary]
		e := bodyEntry{body: next.body, shape: s, geometry: r.geometry, trigger: s.Sensor(), dynamic: r.dynamic, teleported: !proxy && r.teleported}
		if proxy {
			e.proxy = &r
		}
		b.entries[r.id] = e
		b.owners[next.body] = r.id
	}
}

func (r bodyRecord) sameShapes(old *bodyRecord) bool {
	return old != nil && old.dynamic == r.dynamic && old.primary == r.primary && old.geometry == r.geometry && reflect.DeepEqual(old.shapes, r.shapes)
}
