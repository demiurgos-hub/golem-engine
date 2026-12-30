package box3d

import (
	b "github.com/demiurgos-hub/box3d-go"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// ParkAssembly reserves the original volumes using stationary kinematic
// bodies. Keep the accepted states, impulses, forces and handle graph out of
// the active frame. Existing support survives parking without replaying
// impulses. The engine checks contact at the native sample boundary for
// rotating supports and when a slide's transition time cannot be resolved.
func (w *World) ParkAssembly(handles p.AssemblyHandles) error {
	if err := w.guard(); err != nil {
		return err
	}
	seen := make(map[p.BodyHandle]bool, len(handles.Bodies))
	for _, h := range handles.Bodies {
		if _, err := w.findBody(h); err != nil {
			return err
		}
		if seen[h] {
			return p.ErrInvalid
		}
		seen[h] = true
	}
	for _, h := range handles.Bodies {
		for _, other := range w.bodies[h].joints {
			if !seen[other] {
				return p.ErrInvalid
			}
		}
	}
	contacts, err := w.policyContactCandidates(func(h p.BodyHandle) bool { return seen[h] && w.bodies[h].id.GetType() == b.DynamicBody })
	if err != nil {
		return err
	}
	w.preserveContacts(contacts, parkedContact)
	if w.parked == nil {
		w.parked = make(map[p.Handle]bool)
	}
	for _, h := range handles.Bodies {
		v := w.bodies[h]
		w.parked[p.Handle(h)] = true
		delete(w.activeBodies, h)
		delete(w.dirtyBodies, h)
		if v.id.GetType() == b.DynamicBody {
			v.id.SetType(b.KinematicBody)
		}
		if v.desc.Mode != p.Static {
			v.id.SetLinearVelocity(b.Vec3{})
			v.id.SetAngularVelocity(b.Vec3{})
		}
	}
	for _, h := range handles.Colliders {
		w.parked[p.Handle(h)] = true
	}
	for _, h := range handles.Joints {
		w.parked[p.Handle(h)] = true
	}
	for _, h := range handles.RetiringShapes {
		w.parked[p.Handle(h)] = true
	}
	w.changed()
	return nil
}

// ResumeAssembly restores the original handles, motion and activation after
// a rejected move. Native contacts take over as the solver rebuilds each
// pair. The same operation unseals handles for final retirement.
func (w *World) ResumeAssembly(handles p.AssemblyHandles) error {
	if err := w.guard(); err != nil {
		return err
	}
	for _, h := range handles.Bodies {
		if !w.parked[p.Handle(h)] {
			return staleHandle(p.Handle(h))
		}
	}
	for _, h := range handles.Bodies {
		v := w.bodies[h]
		delete(w.parked, p.Handle(h))
		if dynamicMode(v.desc.Mode) && !v.frozen {
			v.id.SetType(b.DynamicBody)
			w.adjustMass(v)
		}
		if v.desc.Mode != p.Static || v.desc.Owner != 0 {
			w.activeBodies[h] = struct{}{}
		}
	}
	for _, h := range handles.Bodies {
		v := w.bodies[h]
		if v.desc.Mode != p.Static {
			v.id.SetLinearVelocity(bv(v.committed.LinearVelocity))
			v.id.SetAngularVelocity(bv(v.committed.AngularVelocity))
		}
	}
	for _, h := range handles.Bodies {
		v := w.bodies[h]
		if v.desc.Enabled && dynamicMode(v.desc.Mode) && !v.committed.Awake {
			v.id.SetAwake(false)
		}
	}
	for _, h := range handles.Colliders {
		delete(w.parked, p.Handle(h))
	}
	for _, h := range handles.Joints {
		delete(w.parked, p.Handle(h))
	}
	for _, h := range handles.RetiringShapes {
		delete(w.parked, p.Handle(h))
	}
	w.changed()
	return nil
}
