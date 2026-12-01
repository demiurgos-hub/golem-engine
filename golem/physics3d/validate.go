package physics3d

import "fmt"

// Validate checks portable geometry before invoking a backend. Compound nesting
// and vertex counts are bounded even when constructed directly rather than loaded.
func (s ShapeDesc) Validate() error { remaining := 1_000_000; return validateShape(s, 0, &remaining) }
func validateShape(s ShapeDesc, depth int, remaining *int) error {
	if depth > 16 || *remaining < 1 {
		return fmt.Errorf("%w: geometry resource limit", ErrInvalid)
	}
	*remaining -= 1
	if !Finite(s.Radius) || s.Radius < 0 {
		return fmt.Errorf("%w: radius", ErrInvalid)
	}
	if (s.Height != nil) != (s.Kind == HeightField) {
		return fmt.Errorf("%w: height field description", ErrInvalid)
	}
	if s.Scale != (Vec3{}) {
		if depth > 0 || s.Kind != Convex && s.Kind != TriangleMesh || !s.Scale.Valid() || abs(s.Scale.X) < MinShapeScale || abs(s.Scale.Y) < MinShapeScale || abs(s.Scale.Z) < MinShapeScale {
			return fmt.Errorf("%w: shape scale", ErrInvalid)
		}
	}
	if s.HullVertexLimit != 0 && (s.Kind != Convex || s.HullVertexLimit < MinHullVertexLimit || s.HullVertexLimit > MaxHullVertexLimit) {
		return fmt.Errorf("%w: hull vertex limit", ErrInvalid)
	}
	switch s.Kind {
	case Sphere:
		if s.Radius <= 0 {
			return fmt.Errorf("%w: sphere radius", ErrInvalid)
		}
	case Capsule:
		if s.Radius <= 0 || !s.PointA.InBounds() || !s.PointB.InBounds() {
			return fmt.Errorf("%w: capsule", ErrInvalid)
		}
	case Box:
		if !s.HalfExtents.InBounds() || s.HalfExtents.X <= 0 || s.HalfExtents.Y <= 0 || s.HalfExtents.Z <= 0 {
			return fmt.Errorf("%w: box extents", ErrInvalid)
		}
	case Convex, TriangleMesh:
		if len(s.Vertices) < 3 || len(s.Vertices) > *remaining {
			return fmt.Errorf("%w: vertex count", ErrInvalid)
		}
		*remaining -= len(s.Vertices)
		for i := range s.Vertices {
			if !s.Vertices[i].InBounds() || !s.ScaledVertex(i).InBounds() {
				return fmt.Errorf("%w: vertex", ErrInvalid)
			}
		}
		if s.Kind == Convex && len(s.Vertices) < 4 {
			return fmt.Errorf("%w: hull vertices", ErrInvalid)
		}
		if s.Kind == TriangleMesh {
			if len(s.Indices) == 0 || len(s.Indices)%3 != 0 || len(s.Indices) > 3_000_000 {
				return fmt.Errorf("%w: triangle indices", ErrInvalid)
			}
			for i := 0; i < len(s.Indices); i += 3 {
				a, b, c := s.Indices[i], s.Indices[i+1], s.Indices[i+2]
				if uint64(a) >= uint64(len(s.Vertices)) || uint64(b) >= uint64(len(s.Vertices)) || uint64(c) >= uint64(len(s.Vertices)) {
					return fmt.Errorf("%w: triangle index", ErrInvalid)
				}
				if s.Vertices[b].Sub(s.Vertices[a]).Cross(s.Vertices[c].Sub(s.Vertices[a])).Length() == 0 {
					return fmt.Errorf("%w: degenerate triangle", ErrInvalid)
				}
			}
		}
	case HeightField:
		h := s.Height
		if depth > 0 || h.Resolution < 2 || h.Resolution > MaxHeightFieldResolution || !Finite(h.SpacingX) || !Finite(h.SpacingZ) || !Finite(h.HeightStep) || h.SpacingX <= 0 || h.SpacingZ <= 0 || h.HeightStep <= 0 {
			return fmt.Errorf("%w: height field grid", ErrInvalid)
		}
		cells := (h.Resolution - 1) * (h.Resolution - 1)
		if len(h.Heights) != h.Resolution*h.Resolution || len(h.Solid) != (cells+7)/8 || cells%8 != 0 && h.Solid[len(h.Solid)-1]>>uint(cells%8) != 0 {
			return fmt.Errorf("%w: height field samples", ErrInvalid)
		}
		_, high := h.HeightRange()
		if !(Vec3{X: float32(h.Resolution-1) * h.SpacingX, Y: high, Z: float32(h.Resolution-1) * h.SpacingZ}).InBounds() {
			return fmt.Errorf("%w: height field extent", ErrInvalid)
		}
	case Compound:
		if len(s.Children) == 0 {
			return fmt.Errorf("%w: empty compound", ErrInvalid)
		}
		for _, child := range s.Children {
			if !child.Pose.Valid() {
				return fmt.Errorf("%w: child transform", ErrInvalid)
			}
			if err := validateShape(child.Shape, depth+1, remaining); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%w: shape kind", ErrInvalid)
	}
	return nil
}

// Validate rejects nonfinite, malformed and out-of-envelope queries.
func (q Query) Validate() error {
	if !q.Pose.Valid() || !q.Translation.Valid() || !q.Pose.Position.Add(q.Translation).InBounds() || q.Mode > All || q.Initial > BlockInitial || q.Backfaces > IncludeBackfaces || q.Filter.Sensors > OnlySensors {
		return ErrInvalid
	}
	switch q.Kind {
	case Ray:
		return nil
	case Sweep, Overlap:
		if err := q.Shape.Validate(); err != nil {
			return err
		}
		end := q.Pose
		end.Position = end.Position.Add(q.Translation)
		if !q.Shape.InBounds(q.Pose) || !q.Shape.InBounds(end) {
			return ErrInvalid
		}
		return nil
	default:
		return ErrInvalid
	}
}

// Validate checks body parameters; body and navigation anchor are distinct poses.
func (d BodyDesc) Validate() error {
	if err := d.Controller.Validate(d.Mode); err != nil {
		return err
	}
	if d.Controller.Enabled && d.AngularVelocity != (Vec3{}) {
		return fmt.Errorf("%w: capsule controller rotation is pose-owned", ErrUnsupported)
	}
	if d.Mode == ExternalPose && (d.LinearVelocity != (Vec3{}) || d.AngularVelocity != (Vec3{})) {
		return fmt.Errorf("%w: external pose requires admitted timed motion", ErrUnsupported)
	}
	if d.Mode > ExternalPose || !d.Pose.Valid() || !d.Anchor.Valid() || !d.LinearVelocity.Valid() || !d.AngularVelocity.Valid() || !Finite(d.Mass) || d.Mass < 0 || ((d.Mode == FreeDynamic || d.Mode == DrivenCharacter) && d.Mass <= 0) || !Finite(d.GravityScale) || !Finite(d.LinearDamping) || d.LinearDamping < 0 || !Finite(d.AngularDamping) || d.AngularDamping < 0 {
		return ErrInvalid
	}
	if d.ManualCenterOfMass && !d.CenterOfMass.InBounds() {
		return ErrInvalid
	}
	if d.ManualInertia && (!d.InertiaTensor.Valid() || d.InertiaTensor.X <= 0 || d.InertiaTensor.Y <= 0 || d.InertiaTensor.Z <= 0 || !d.InertiaRotation.Valid()) {
		return ErrInvalid
	}
	return nil
}

// Validate checks finite world settings and bounded scheduling configuration.
func (c Config) Validate() error {
	if c.SolverVelocityIterations < 1 || c.SolverVelocityIterations > 16 || c.SolverRelaxIterations < 1 || c.SolverRelaxIterations > 16 {
		return ErrInvalid
	}
	if !c.Gravity.Valid() || c.Substeps < 1 || c.Substeps > 128 || c.TickRate < 1 || c.TickRate > 1000 || c.Workers < 1 || c.Workers > 64 {
		return ErrInvalid
	}
	if !Finite(c.PoseMargin) || c.PoseMargin < 0 || c.PoseMargin > 100 {
		return ErrInvalid
	}
	return nil
}
