package box3d

import (
	"fmt"

	b "github.com/demiurgos-hub/box3d-go"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// CreateCollider attaches independent collider geometry and metadata to a body.
func (w *World) CreateCollider(d p.ColliderDesc) (p.ColliderHandle, error) {
	if err := w.guard(); err != nil {
		return p.ColliderHandle{}, err
	}
	v, err := w.findBody(d.Body)
	if err != nil {
		return p.ColliderHandle{}, err
	}
	s, ok := w.shapes[d.Shape]
	if !ok || w.parked[p.Handle(d.Shape)] {
		return p.ColliderHandle{}, staleHandle(p.Handle(d.Shape))
	}
	if !d.LocalPose.Valid() || !p.Finite(d.Density) || d.Density < 0 || !p.Finite(d.Material.Friction) || d.Material.Friction < 0 || !p.Finite(d.Material.Restitution) || d.Material.Restitution < 0 || d.Material.Restitution > 1 || !p.Finite(d.Material.RollingResistance) || d.Material.RollingResistance < 0 {
		return p.ColliderHandle{}, p.ErrInvalid
	}
	if !geometryInBounds(s.desc, w.bodyState(d.Body, v).Pose.Compose(d.LocalPose)) {
		return p.ColliderHandle{}, fmt.Errorf("%w: collider geometry exceeds coordinate envelope", p.ErrInvalid)
	}
	if !d.Roles.Solid && !d.Roles.Sensor && !d.Roles.Query {
		return p.ColliderHandle{}, fmt.Errorf("%w: collider has no role", p.ErrInvalid)
	}
	if d.Unlisted && d.Roles != (p.Roles{Sensor: true}) {
		return p.ColliderHandle{}, fmt.Errorf("%w: only a collider with the sensor role alone can be unlisted", p.ErrInvalid)
	}
	if v.id.GetJointCount() != 0 {
		return p.ColliderHandle{}, fmt.Errorf("%w: rebuild joints before changing body mass", p.ErrBusy)
	}
	if s.desc.Kind == p.HeightField && v.desc.Mode != p.Static {
		return p.ColliderHandle{}, fmt.Errorf("%w: height fields require a static body", p.ErrUnsupported)
	}
	if containsMesh(s.desc) && v.desc.Mode != p.Static && (!w.config.Continuous || v.desc.Mode == p.FreeDynamic || v.desc.Mode == p.DrivenCharacter) {
		return p.ColliderHandle{}, fmt.Errorf("%w: moving triangle collision requires a kinematic body and continuous motion admission", p.ErrUnsupported)
	}
	d.Material, err = w.registerMaterial(d.Material)
	if err != nil {
		return p.ColliderHandle{}, err
	}
	c := &collider{desc: d, children: map[b.ShapeID]uint32{}}
	identity, err := w.claimHandle()
	if err != nil {
		return p.ColliderHandle{}, err
	}
	h := p.ColliderHandle(identity)
	if d.Enabled {
		if err := w.attachCookedGeometry(v, c, s.cooked, d.LocalPose); err != nil {
			for _, id := range c.shapes {
				id.Destroy(true)
			}
			w.releaseHandle(identity)
			return p.ColliderHandle{}, err
		}
	}
	w.colliders[h] = c
	w.handleBindings[h.Index].collider = c
	if c.desc.Roles.Sensor {
		if w.sensorColliders == nil {
			w.sensorColliders = map[p.ColliderHandle]*collider{}
		}
		w.sensorColliders[h] = c
	}
	s.refs++
	v.colliders = append(v.colliders, h)
	v.reachKnown = false
	for _, id := range c.shapes {
		w.bindNativeShape(id, h, c, v)
	}
	w.adjustMass(v)
	w.changedBody(d.Body)
	return h, nil
}
func containsMesh(s p.ShapeDesc) bool {
	if s.Kind == p.TriangleMesh || s.Kind == p.HeightField {
		return true
	}
	for _, c := range s.Children {
		if containsMesh(c.Shape) {
			return true
		}
	}
	return false
}
func backendShapeDefinition(c *collider) b.ShapeDef {
	d := b.DefaultShapeDef()
	// No d.Name, as with bodies: Box3D's name cache would keep every collider ID forever.
	d.Density = c.desc.Density
	d.Filter = b.Filter{CategoryBits: c.desc.Filter.Category, MaskBits: c.desc.Filter.Mask, GroupIndex: c.desc.Filter.Group}
	d.IsSensor = !c.desc.Roles.Solid
	d.Unlisted = c.desc.Unlisted
	d.EnableSensorEvents = c.desc.Roles.Solid || c.desc.Roles.Sensor
	d.EnableContactEvents = c.desc.Roles.Solid
	d.EnableHitEvents = c.desc.Roles.Solid
	d.BaseMaterial = b.DefaultSurfaceMaterial()
	d.BaseMaterial.Friction = c.desc.Material.Friction
	d.BaseMaterial.Restitution = c.desc.Material.Restitution
	d.BaseMaterial.RollingResistance = c.desc.Material.RollingResistance
	d.BaseMaterial.UserMaterialId = c.desc.Material.ID
	return d
}
func (w *World) adjustMass(v *body) {
	if v.desc.Mode != p.FreeDynamic && v.desc.Mode != p.DrivenCharacter {
		return
	}
	// Recompute from geometry before each override so repeated collider changes
	// cannot accumulate scaling or a manually shifted centre of mass.
	v.id.ApplyMassFromShapes()
	m := v.id.GetMassData()
	if m.Mass > 0 && v.desc.Mass > 0 {
		scale := v.desc.Mass / m.Mass
		m.Mass = v.desc.Mass
		m.Inertia.Cx = b.MulSV(scale, m.Inertia.Cx)
		m.Inertia.Cy = b.MulSV(scale, m.Inertia.Cy)
		m.Inertia.Cz = b.MulSV(scale, m.Inertia.Cz)
	}
	m.Mass = v.desc.Mass
	if v.desc.ManualCenterOfMass {
		center := bv(v.desc.CenterOfMass)
		m.Inertia = b.AddMM(m.Inertia, b.Steiner(m.Mass, b.Sub(m.Center, center)))
		m.Center = center
	}
	if v.desc.ManualInertia {
		i := v.desc.InertiaTensor
		principal := b.Matrix3{Cx: b.Vec3{X: i.X}, Cy: b.Vec3{Y: i.Y}, Cz: b.Vec3{Z: i.Z}}
		rotation := b.MakeMatrixFromQuat(bq(v.desc.InertiaRotation))
		m.Inertia = b.MulMM(b.MulMM(rotation, principal), b.Transpose(rotation))
	}
	v.id.SetMassData(m)
}

// DestroyCollider invalidates all exact child identities and emits cleanup exits.
func (w *World) DestroyCollider(h p.ColliderHandle, reason p.CleanupReason) error {
	if err := w.guard(); err != nil {
		return err
	}
	c, ok := w.colliders[h]
	if !ok || w.parked[p.Handle(h)] {
		return staleHandle(p.Handle(h))
	}
	v := w.bodies[c.desc.Body]
	if v.id.GetJointCount() != 0 {
		return fmt.Errorf("%w: rebuild joints before changing body mass", p.ErrBusy)
	}
	for _, id := range c.shapes {
		w.unbindNativeShape(id)
		id.Destroy(true)
	}
	for i, x := range v.colliders {
		if x == h {
			v.colliders = append(v.colliders[:i], v.colliders[i+1:]...)
			break
		}
	}
	w.releaseColliderShape(c.desc.Shape)
	v.reachKnown = false
	w.cleanup = append(w.cleanup, w.tracker.Remove(h, reason, w.revision+1)...)
	delete(w.colliders, h)
	w.releaseHandle(p.Handle(h))
	delete(w.sensorColliders, h)
	w.adjustMass(v)
	w.changedBody(c.desc.Body)
	return nil
}

// SetColliderShape replaces a sphere or capsule collider's geometry and local
// pose with another shape of the same kind. The collider keeps its native
// leaf, so its handle and accepted contact pairs survive and no event is
// emitted; the next frame reports only gained and lost overlaps.
func (w *World) SetColliderShape(h p.ColliderHandle, shape p.ShapeHandle, local p.Pose) error {
	if err := w.guard(); err != nil {
		return err
	}
	c, ok := w.colliders[h]
	if !ok || w.parked[p.Handle(h)] {
		return staleHandle(p.Handle(h))
	}
	next, ok := w.shapes[shape]
	if !ok || w.parked[p.Handle(shape)] {
		return staleHandle(p.Handle(shape))
	}
	if !local.Valid() {
		return p.ErrInvalid
	}
	previous := w.shapes[c.desc.Shape]
	if len(previous.cooked.leaves) != 1 || len(next.cooked.leaves) != 1 {
		return fmt.Errorf("%w: only single sphere and capsule colliders change shape in place", p.ErrUnsupported)
	}
	leaf := next.cooked.leaves[0]
	if kind := leaf.desc.Kind; kind != previous.cooked.leaves[0].desc.Kind || kind != p.Sphere && kind != p.Capsule {
		return fmt.Errorf("%w: only single sphere and capsule colliders change shape in place", p.ErrUnsupported)
	}
	v := w.bodies[c.desc.Body]
	if v.id.GetJointCount() != 0 {
		return fmt.Errorf("%w: rebuild joints before changing body mass", p.ErrBusy)
	}
	if !geometryInBounds(next.desc, w.bodyState(c.desc.Body, v).Pose.Compose(local)) {
		return fmt.Errorf("%w: collider geometry exceeds coordinate envelope", p.ErrInvalid)
	}
	for _, id := range c.shapes {
		pose := local.Compose(leaf.pose)
		if leaf.desc.Kind == p.Sphere {
			sphere := nativeSphere(leaf, pose)
			id.SetSphere(&sphere)
		} else {
			capsule := nativeCapsule(leaf, pose)
			id.SetCapsule(&capsule)
		}
	}
	next.refs++
	w.releaseColliderShape(c.desc.Shape)
	c.desc.Shape, c.desc.LocalPose = shape, local
	v.contactEdit = w.lastFrame
	v.reachKnown = false
	w.adjustMass(v)
	w.changedBody(c.desc.Body)
	return nil
}

func (w *World) releaseColliderShape(h p.ShapeHandle) {
	s := w.shapes[h]
	s.refs--
	if s.private && s.refs == 0 {
		delete(w.shapes, h)
		w.releaseHandle(p.Handle(h))
	}
}

// SetColliderEnabled turns one collider off or on without replacing it. Turning
// it off removes its native geometry and ends its contact pairs with Disabled
// cleanup exits, as disabling its body does; turning it on restores the
// geometry, so the next frame reports every current overlap as Enter.
func (w *World) SetColliderEnabled(h p.ColliderHandle, enabled bool) error {
	if err := w.guard(); err != nil {
		return err
	}
	c, ok := w.colliders[h]
	if !ok || w.parked[p.Handle(h)] {
		return staleHandle(p.Handle(h))
	}
	if c.desc.Enabled == enabled {
		return nil
	}
	v := w.bodies[c.desc.Body]
	if v.id.GetJointCount() != 0 {
		return fmt.Errorf("%w: rebuild joints before changing body mass", p.ErrBusy)
	}
	if enabled {
		if err := w.attachCookedGeometry(v, c, w.shapes[c.desc.Shape].cooked, c.desc.LocalPose); err != nil {
			w.detachGeometry(c)
			return err
		}
		for _, id := range c.shapes {
			w.bindNativeShape(id, h, c, v)
		}
	} else {
		w.detachGeometry(c)
		w.cleanup = append(w.cleanup, w.tracker.Remove(h, p.Disabled, w.revision+1)...)
	}
	c.desc.Enabled = enabled
	v.reachKnown = false
	w.adjustMass(v)
	w.changedBody(c.desc.Body)
	return nil
}

// detachGeometry destroys a collider's native leaves and forgets their bindings.
func (w *World) detachGeometry(c *collider) {
	for _, id := range c.shapes {
		w.unbindNativeShape(id)
		id.Destroy(true)
	}
	c.shapes = nil
	clear(c.children)
}

var _ p.ColliderEditor = (*World)(nil)
