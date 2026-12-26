package box3d

import (
	"fmt"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// CaptureBody copies one accepted, synchronized body without native handles.
// Each collider references the shape at the same slice index.
func (w *World) CaptureBody(h p.BodyHandle) (p.CheckpointBody, []p.CheckpointCollider, []p.ShapeDesc, error) {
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
	for _, j := range w.joints {
		if j.desc.A == h || j.desc.B == h {
			return out, nil, nil, fmt.Errorf("%w: joint across Workers", p.ErrUnsupported)
		}
	}
	d := b.desc
	s := b.committed
	d.Pose, d.LinearVelocity, d.AngularVelocity, d.Enabled, d.Awake = s.Pose, s.LinearVelocity, s.AngularVelocity, s.Enabled, s.Awake
	out = p.CheckpointBody{Description: d, Torque: b.torque, ControllerFallSpeed: b.fallSpeed}
	if d.Mode == p.ExternalPose {
		out.ExternalVelocity, out.ExternalAngularVelocity = d.LinearVelocity, d.AngularVelocity
		out.Description.LinearVelocity = p.Vec3{}
		out.Description.AngularVelocity = p.Vec3{}
	}
	for _, f := range b.forces {
		out.Forces = append(out.Forces, p.CheckpointForce{Force: f.force, Point: f.point})
	}
	for _, c := range b.colliders {
		collider := w.colliders[c].desc
		shape := w.shapes[collider.Shape]
		colliders = append(colliders, p.CaptureCollider(collider, d.ID, shape.desc.ID))
		shapes = append(shapes, copyShape(shape.desc))
	}
	return out, colliders, shapes, nil
}

// ImportBody creates an independently owned body and its private collider geometry.
func (w *World) ImportBody(im p.CheckpointBody, colliders []p.CheckpointCollider, shapes []p.ShapeDesc) (p.BodyHandle, error) {
	if len(colliders) != len(shapes) {
		return p.BodyHandle{}, p.ErrInvalid
	}
	h, err := w.CreateBody(im.Description)
	if err != nil {
		return h, err
	}
	b := w.bodies[h]
	for i, c := range colliders {
		shape, e := w.CreateShape(shapes[i])
		if e != nil {
			err = e
			break
		}
		b.imported = append(b.imported, shape)
		if _, err = w.CreateCollider(c.Description(h, shape)); err != nil {
			break
		}
	}
	if err == nil {
		err = w.CorrectBody(h, im)
	}
	if err != nil {
		_ = w.DestroyBody(h, p.Deleted)
		_ = w.Synchronize()
		return p.BodyHandle{}, err
	}
	return h, nil
}

// CorrectBody resets a predicted body to the latest owner pose, motion and intent.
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
	if b.desc.Mode != d.Mode || b.desc.Controller.Enabled != d.Controller.Enabled {
		return p.ErrUnsupported
	}
	if err = d.Validate(); err != nil {
		return err
	}
	if err = w.SetPose(h, d.Pose); err != nil {
		return err
	}
	if err = w.SetVelocity(h, d.LinearVelocity, d.AngularVelocity); err != nil {
		return err
	}
	if b.desc.Enabled != d.Enabled {
		if err = w.SetEnabled(h, d.Enabled); err != nil {
			return err
		}
	}
	b.desc.Controller = d.Controller
	b.fallSpeed = im.ControllerFallSpeed
	b.id.SetAwake(d.Awake)
	b.forces = b.forces[:0]
	b.torque = p.Vec3{}
	for _, f := range im.Forces {
		if err = w.ApplyForce(h, f.Force, f.Point); err != nil {
			return err
		}
	}
	if im.Torque != (p.Vec3{}) {
		return w.ApplyTorque(h, im.Torque)
	}
	return nil
}
