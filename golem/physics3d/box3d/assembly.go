package box3d

import (
	"errors"
	"fmt"
	"sort"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

var _ p.AssemblyWorld = (*World)(nil)

// RefreshAssemblySupport probes a staged controller after Synchronize. Exclude
// obsolete proxies and departing bodies, leaving newly staged platforms eligible.
// The support reported by Body is updated without moving the controller.
func (w *World) RefreshAssemblySupport(h p.BodyHandle, exclude []p.BodyHandle) (p.CharacterSupport, error) {
	if err := w.queryReady(); err != nil {
		return p.CharacterSupport{}, err
	}
	v, err := w.findBody(h)
	if err != nil {
		return p.CharacterSupport{}, err
	}
	if !v.desc.Controller.Enabled {
		return p.CharacterSupport{}, p.ErrUnsupported
	}
	if _, _, err := w.probeControllerExcluding(h, exclude); err != nil {
		return p.CharacterSupport{}, err
	}
	v.committed.Support = v.support
	w.mutation++
	return v.support, nil
}

// JointComponent walks only the joint adjacency of the requested body.
// Shared static geometry is an authority boundary, never a bridge.
func (w *World) JointComponent(h p.BodyHandle) ([]p.BodyHandle, bool, error) {
	if err := w.guard(); err != nil {
		return nil, false, err
	}
	b, err := w.findBody(h)
	if err != nil || len(b.joints) == 0 {
		return nil, false, err
	}
	return w.expandBodies([]p.BodyHandle{h})
}

func (w *World) expandBodies(seeds []p.BodyHandle) ([]p.BodyHandle, bool, error) {
	seen := make(map[p.BodyHandle]bool, len(seeds))
	bodies := make([]p.BodyHandle, 0, len(seeds))
	for _, h := range seeds {
		if !seen[h] {
			seen[h] = true
			bodies = append(bodies, h)
		}
	}
	anchored := false
	for i := 0; i < len(bodies); i++ {
		b, err := w.findBody(bodies[i])
		if err != nil {
			return nil, false, err
		}
		if b.desc.Mode == p.Static {
			anchored = anchored || len(b.joints) > 0
			continue
		}
		for _, other := range b.joints {
			if seen[other] {
				continue
			}
			seen[other] = true
			if w.bodies[other].desc.Mode == p.Static {
				anchored = true
				continue
			}
			bodies = append(bodies, other)
		}
	}
	sort.Slice(bodies, func(i, j int) bool { return bodies[i].Index < bodies[j].Index })
	return bodies, anchored, nil
}

// CaptureAssembly copies complete mobile components, including unowned helpers,
// from a synchronized world. The returned local handles stay out of the image.
func (w *World) CaptureAssembly(seeds []p.BodyHandle) (p.Assembly, p.AssemblyHandles, error) {
	var a p.Assembly
	var handles p.AssemblyHandles
	if err := w.queryReady(); err != nil {
		return a, handles, err
	}
	if len(seeds) == 0 {
		return a, handles, p.ErrInvalid
	}
	bodies, anchored, err := w.expandBodies(seeds)
	if err != nil {
		return a, handles, err
	}
	if anchored {
		return a, handles, fmt.Errorf("%w: joint to static world", p.ErrUnsupported)
	}
	handles.Bodies = bodies
	bodyIndex := make(map[p.BodyHandle]int, len(bodies))
	shapeIndex := make(map[p.ShapeHandle]int)
	var refs []int
	for i, h := range bodies {
		b := w.bodies[h]
		bodyIndex[h] = i
		a.Bodies = append(a.Bodies, bodyRecord(b))
		for _, ch := range b.colliders {
			d := w.colliders[ch].desc
			index, ok := shapeIndex[d.Shape]
			if !ok {
				index = len(a.Shapes)
				shapeIndex[d.Shape] = index
				handles.Shapes = append(handles.Shapes, d.Shape)
				a.Shapes = append(a.Shapes, copyShape(w.shapes[d.Shape].desc))
				refs = append(refs, 0)
			}
			refs[index]++
			handles.Colliders = append(handles.Colliders, ch)
			a.Colliders = append(a.Colliders, p.AssemblyCollider{Body: i, Shape: index, Description: w.colliderRecord(d)})
		}
		for j := range b.joints {
			if w.joints[j].desc.A == h {
				handles.Joints = append(handles.Joints, j)
			}
		}
	}
	for i, h := range handles.Shapes {
		if s := w.shapes[h]; s.private && s.refs == refs[i] {
			handles.RetiringShapes = append(handles.RetiringShapes, h)
		}
	}
	sort.Slice(handles.Joints, func(i, j int) bool { return handles.Joints[i].Index < handles.Joints[j].Index })
	for _, j := range handles.Joints {
		d := w.joints[j].desc
		x, y := bodyIndex[d.A], bodyIndex[d.B]
		d.A, d.B = p.BodyHandle{}, p.BodyHandle{}
		a.Joints = append(a.Joints, p.AssemblyJoint{A: x, B: y, Description: d})
	}
	return a, handles, nil
}

// ImportAssembly stages bodies and private shared geometry before creating
// constraints. Failure rolls back only this import. Synchronize before queries.
func (w *World) ImportAssembly(a p.Assembly) (p.AssemblyHandles, error) {
	if err := w.guard(); err != nil {
		return p.AssemblyHandles{}, err
	}
	if err := a.Validate(); err != nil {
		return p.AssemblyHandles{}, err
	}
	var h p.AssemblyHandles
	fail := func(err error) (p.AssemblyHandles, error) {
		var cleanup error
		for _, body := range h.Bodies {
			cleanup = errors.Join(cleanup, w.DestroyBody(body, p.Deleted))
		}
		for _, shape := range h.Shapes {
			cleanup = errors.Join(cleanup, w.DestroyShape(shape))
		}
		cleanup = errors.Join(cleanup, w.Synchronize())
		if cleanup != nil {
			w.stats.Fault = cleanup
			return p.AssemblyHandles{}, errors.Join(p.ErrFaulted, err, cleanup)
		}
		return p.AssemblyHandles{}, err
	}
	for _, record := range a.Bodies {
		body, err := w.CreateBody(record.Description)
		if err != nil {
			return fail(err)
		}
		h.Bodies = append(h.Bodies, body)
	}
	for _, desc := range a.Shapes {
		shape, err := w.CreateShape(desc)
		if err != nil {
			return fail(err)
		}
		h.Shapes = append(h.Shapes, shape)
	}
	for _, c := range a.Colliders {
		collider, err := w.CreateCollider(c.Description.Description(h.Bodies[c.Body], h.Shapes[c.Shape]))
		if err != nil {
			return fail(err)
		}
		h.Colliders = append(h.Colliders, collider)
	}
	for _, j := range a.Joints {
		d := j.Description
		d.A, d.B = h.Bodies[j.A], h.Bodies[j.B]
		joint, err := w.CreateJoint(d)
		if err != nil {
			return fail(err)
		}
		h.Joints = append(h.Joints, joint)
	}
	// Attaching geometry changes the COM. Restore velocities only afterwards,
	// then restore activation last because a joint can wake the whole island.
	for i, body := range h.Bodies {
		if a.Bodies[i].Description.Controller.Enabled {
			if _, err := w.controllerGeometry(body); err != nil {
				return fail(err)
			}
		}
		w.restoreMotion(body, a.Bodies[i])
	}
	for i, body := range h.Bodies {
		w.bodies[body].id.SetAwake(a.Bodies[i].Description.Awake)
	}
	for _, shape := range h.Shapes {
		w.shapes[shape].private = true
	}
	h.RetiringShapes = append([]p.ShapeHandle(nil), h.Shapes...)
	return h, nil
}
