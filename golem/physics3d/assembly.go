package physics3d

import "fmt"

// Assembly is an owned, in-process transfer of one or more complete mobile
// components. References are zero-based indices, independent of authored IDs.
// As with checkpoints, solver caches and support handles are not transferable.
type Assembly struct {
	Bodies    []CheckpointBody
	Shapes    []ShapeDesc
	Colliders []AssemblyCollider
	Joints    []AssemblyJoint
}

// AssemblyCollider identifies its body and shared shape by index. The content
// references in Description are metadata only.
type AssemblyCollider struct {
	Body, Shape int
	Description CheckpointCollider
}

// AssemblyJoint uses body indices for both endpoints. The corresponding
// handle fields in Description must be zero.
type AssemblyJoint struct {
	A, B        int
	Description JointDesc
}

// AssemblyHandles pairs each record with its local identity in the same order.
// RetiringShapes lists only private shapes destroyed with these bodies. Other
// shapes can be shared with unrelated bodies or owned by the application.
type AssemblyHandles struct {
	Bodies         []BodyHandle
	Shapes         []ShapeHandle
	Colliders      []ColliderHandle
	Joints         []JointHandle
	RetiringShapes []ShapeHandle
}

// AssemblyWorld adds tick-owned component discovery, replica projection and
// migration to World. It is optional outside partitioned simulation.
type AssemblyWorld interface {
	PlacementValidator
	// JointComponent returns nil for an isolated body. Otherwise it includes
	// the seed and connected mobile helpers, stopping at static attachments.
	JointComponent(BodyHandle) (bodies []BodyHandle, anchored bool, err error)
	// CaptureReplica returns a detached image suitable for ImportBody. A
	// jointed body projects as kinematic geometry without solver constraints.
	CaptureReplica(BodyHandle) (CheckpointBody, []CheckpointCollider, []ShapeDesc, error)
	ImportBody(CheckpointBody, []CheckpointCollider, []ShapeDesc) (BodyHandle, error)
	CorrectBody(BodyHandle, CheckpointBody) error
	// CaptureAssembly expands all seeds, rejecting any anchored component.
	// ImportAssembly creates independent handles and cleans up on failure.
	// Destroying all imported bodies also releases their private geometry.
	CaptureAssembly([]BodyHandle) (Assembly, AssemblyHandles, error)
	ImportAssembly(Assembly) (AssemblyHandles, error)
	// ValidateAssemblyPlacement adds exact local exclusions to ValidatePlacement.
	// The body itself is always excluded. Synchronize before validation.
	ValidateAssemblyPlacement(BodyHandle, Pose, float32, []BodyHandle) (bool, error)
}

// Validate checks portable motion state and all local references. The backend
// must additionally validate geometry, controller and joint semantics.
func (a Assembly) Validate() error {
	if len(a.Bodies) == 0 {
		return ErrInvalid
	}
	for i, b := range a.Bodies {
		if err := b.Description.Validate(); err != nil {
			return fmt.Errorf("assembly body %d: %w", i, err)
		}
		if !b.Torque.Valid() || !Finite(b.ControllerFallSpeed) || !b.ExternalVelocity.Valid() ||
			!b.ExternalAngularVelocity.Valid() || b.Description.Mode != ExternalPose &&
			(b.ExternalVelocity != (Vec3{}) || b.ExternalAngularVelocity != (Vec3{})) {
			return fmt.Errorf("%w: assembly body %d motion", ErrInvalid, i)
		}
		for _, f := range b.Forces {
			if !f.Force.Valid() || !f.Point.InBounds() {
				return fmt.Errorf("%w: assembly body %d force", ErrInvalid, i)
			}
		}
	}
	used := make([]bool, len(a.Shapes))
	for i, c := range a.Colliders {
		if c.Body < 0 || c.Body >= len(a.Bodies) || c.Shape < 0 || c.Shape >= len(a.Shapes) {
			return fmt.Errorf("%w: assembly collider %d references", ErrInvalid, i)
		}
		used[c.Shape] = true
	}
	for i, ok := range used {
		if !ok {
			return fmt.Errorf("%w: unused assembly shape %d", ErrInvalid, i)
		}
	}
	for i, j := range a.Joints {
		if j.A < 0 || j.A >= len(a.Bodies) || j.B < 0 || j.B >= len(a.Bodies) || j.A == j.B ||
			j.Description.A != (BodyHandle{}) || j.Description.B != (BodyHandle{}) {
			return fmt.Errorf("%w: assembly joint %d references", ErrInvalid, i)
		}
		if a.Bodies[j.A].Description.Mode == Static || a.Bodies[j.B].Description.Mode == Static {
			return fmt.Errorf("%w: anchored assembly joint %d", ErrUnsupported, i)
		}
	}
	return nil
}
