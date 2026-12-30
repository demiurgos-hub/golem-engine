package box3d

import (
	"fmt"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// CaptureBody copies one accepted, synchronized unjointed body without native handles.
// Each collider references the shape at the same slice index.
func (w *World) CaptureBody(h p.BodyHandle) (p.CheckpointBody, []p.CheckpointCollider, []p.ShapeDesc, error) {
	return w.captureBody(h, false)
}

// CaptureReplica copies a synchronized body for local collision prediction.
// A constrained body follows the sampled body origin and anchor exactly. It
// must not integrate a previous angular velocity about an unconstrained COM.
func (w *World) CaptureReplica(h p.BodyHandle) (p.CheckpointBody, []p.CheckpointCollider, []p.ShapeDesc, error) {
	return w.captureBody(h, true)
}

func (w *World) captureBody(h p.BodyHandle, replica bool) (p.CheckpointBody, []p.CheckpointCollider, []p.ShapeDesc, error) {
	var out p.CheckpointBody
	var colliders []p.CheckpointCollider
	var shapes []p.ShapeDesc
	if err := w.guard(); err != nil {
		return out, nil, nil, err
	}
	if w.dirty {
		return out, nil, nil, p.ErrBusy
	}
	b, err := w.findBody(h)
	if err != nil {
		return out, nil, nil, err
	}
	if len(b.joints) != 0 && !replica {
		return out, nil, nil, fmt.Errorf("%w: use CaptureAssembly for a jointed body", p.ErrUnsupported)
	}
	if len(b.joints) == 0 {
		out = bodyRecord(b)
	} else {
		d := p.DefaultBody(p.Kinematic)
		d.ID, d.Owner, d.Enabled = b.desc.ID, b.desc.Owner, b.committed.Enabled
		d.Pose, d.Anchor = b.committed.Pose, b.desc.Anchor
		if pivot := b.committed.Anchor.Position; pivot != d.Pose.Transform(d.Anchor.Position) {
			// A fixed hinge's pivot can differ slightly from the solved local
			// point. Preserve both the actual collider pose and gameplay pivot.
			d.Anchor.Position = d.Pose.Rotation.Conjugate().Rotate(pivot.Sub(d.Pose.Position))
		}
		out = p.CheckpointBody{Description: d}
	}
	for _, c := range b.colliders {
		collider := w.colliders[c].desc
		shape := w.shapes[collider.Shape]
		colliders = append(colliders, w.colliderRecord(collider))
		shapes = append(shapes, copyShape(shape.desc))
	}
	return out, colliders, shapes, nil
}

func (w *World) colliderRecord(d p.ColliderDesc) p.CheckpointCollider {
	// Interned material IDs are local to the world, like shape handles.
	key := d.Material
	key.ID = 0
	if w.materialKeys[key] == d.Material.ID {
		d.Material.ID = 0
	}
	return p.CaptureCollider(d, w.bodies[d.Body].desc.ID, w.shapes[d.Shape].desc.ID)
}

func bodyRecord(b *body) p.CheckpointBody {
	d := b.desc
	s := b.committed
	d.Pose, d.LinearVelocity, d.AngularVelocity, d.Enabled, d.Awake = s.Pose, s.LinearVelocity, s.AngularVelocity, s.Enabled, s.Awake
	out := p.CheckpointBody{Description: d, Torque: b.torque, ControllerFallSpeed: b.fallSpeed}
	if d.Mode == p.ExternalPose {
		out.ExternalVelocity, out.ExternalAngularVelocity = d.LinearVelocity, d.AngularVelocity
		out.Description.LinearVelocity = p.Vec3{}
		out.Description.AngularVelocity = p.Vec3{}
	}
	for _, f := range b.forces {
		out.Forces = append(out.Forces, p.CheckpointForce{Force: f.force, Point: f.point})
	}
	return out
}

// ImportBody creates an independently owned body and its private collider geometry.
func (w *World) ImportBody(im p.CheckpointBody, colliders []p.CheckpointCollider, shapes []p.ShapeDesc) (p.BodyHandle, error) {
	if len(colliders) != len(shapes) {
		return p.BodyHandle{}, p.ErrInvalid
	}
	a := p.Assembly{Bodies: []p.CheckpointBody{im}, Shapes: shapes, Colliders: make([]p.AssemblyCollider, len(colliders))}
	for i, c := range colliders {
		a.Colliders[i] = p.AssemblyCollider{Shape: i, Description: c}
	}
	handles, err := w.ImportAssembly(a)
	if err != nil {
		return p.BodyHandle{}, err
	}
	return handles.Bodies[0], nil
}

// CorrectBody resets a predicted body to the latest owner pose, motion and intent.
// A kinematic projection may also update its local gameplay pivot.
// Synchronize before queries. Geometry and motion policy must still match.
func (w *World) CorrectBody(h p.BodyHandle, im p.CheckpointBody) error {
	if err := w.guard(); err != nil {
		return err
	}
	b, err := w.findBody(h)
	if err != nil {
		return err
	}
	d := im.Description
	if len(b.joints) != 0 || b.desc.Mode != d.Mode || b.desc.Controller.Enabled != d.Controller.Enabled ||
		b.desc.Anchor != d.Anchor && d.Mode != p.Kinematic {
		return p.ErrUnsupported
	}
	if err = (p.Assembly{Bodies: []p.CheckpointBody{im}}).Validate(); err != nil {
		return err
	}
	if !d.Pose.Compose(d.Anchor).Valid() {
		return p.ErrInvalid
	}
	if err = w.SetPose(h, d.Pose); err != nil {
		return err
	}
	if b.desc.Enabled != d.Enabled {
		if err = w.SetEnabled(h, d.Enabled); err != nil {
			return err
		}
	}
	b.desc.Anchor = d.Anchor
	w.restoreMotion(h, im)
	b.id.SetAwake(d.Awake)
	return nil
}

func (w *World) restoreMotion(h p.BodyHandle, im p.CheckpointBody) {
	b := w.bodies[h]
	d := im.Description
	linear, angular := d.LinearVelocity, d.AngularVelocity
	if d.Mode == p.ExternalPose {
		// Simulate resets external velocities before integration. Keep the
		// previous path's reported velocity through intervening synchronizations.
		linear, angular = im.ExternalVelocity, im.ExternalAngularVelocity
	}
	b.id.SetLinearVelocity(bv(linear))
	b.id.SetAngularVelocity(bv(angular))
	b.desc.Controller = d.Controller
	b.fallSpeed = im.ControllerFallSpeed
	b.support = p.CharacterSupport{}
	b.forces = b.forces[:0]
	b.torque = im.Torque
	for _, f := range im.Forces {
		b.forces = append(b.forces, forceCommand{force: f.Force, point: f.Point})
	}
	w.changedBody(h)
}
