package collisioncp

import (
	"errors"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/jakecoffman/cp/v2"
)

// ProjectBody captures a detached prediction body. A constrained body follows
// the authoritative physical origin and angle as a kinematic copy. Its joint,
// custom callbacks and stationary gameplay anchor stay on the source.
func (b *CpBackend) ProjectBody(id int64) (collision.Projection, error) {
	e, ok := b.entries[id]
	if !ok {
		return nil, nil
	}
	var image bodyRecord
	if e.circle != nil {
		image = deferredRecord(id, e)
	} else {
		var err error
		image, _, err = b.record(e.body, true)
		if err != nil {
			return nil, err
		}
		if image.primary < 0 || image.id != id {
			return nil, errors.New("collisioncp: missing projection binding")
		}
		var jointed bool
		e.body.EachConstraint(func(*cp.Constraint) { jointed = true })
		if jointed {
			image.dynamic = false
			image.velocity, image.force = cp.Vector{}, cp.Vector{}
			image.spin, image.torque = 0, 0
		}
	}
	return func(dst collision.Backend, filter *collision.LayerFilter) error {
		d, ok := dst.(*CpBackend)
		if !ok || d == nil {
			return errors.New("collisioncp: incompatible projection backend")
		}
		if spaceLocked(d.space) {
			return errors.New("collisioncp: projection during solver step")
		}
		r := image
		if filter != nil {
			r.shapes = slices.Clone(image.shapes)
			r.shapes[r.primary].filter.Categories = uint(filter.Layer)
			r.shapes[r.primary].filter.Mask = uint(filter.Mask)
		}
		if old, exists := d.entries[id]; exists {
			if old.proxy == nil || old.guard {
				return errors.New("collisioncp: projection would overwrite local body")
			}
			if r.sameShapes(old.proxy) {
				r.applyMotion(old.body)
				old.body.EachShape(d.markDirty)
				return nil
			}
			d.Remove(id)
		}
		d.materializeSpace()
		d.installBody(r.stage(), true)
		return nil
	}, nil
}

// RemoveProjection removes a remote copy only if it is still registered as one.
func (b *CpBackend) RemoveProjection(id int64) {
	if e := b.entries[id]; e.proxy != nil && !e.guard {
		b.Remove(id)
	}
}

// SetTeleportGuard installs the owning Worker's additional group guard.
// The runtime installs this for partitioned simulations.
func (b *CpBackend) SetTeleportGuard(allow func(int64) bool) { b.guardTeleport = allow }

// TryTeleportBody rejects individual movement of constrained or grouped
// bodies. Use Worker.Teleport on the lead for coordinated teleports.
func (b *CpBackend) TryTeleportBody(id int64, x, y float64) error {
	e, ok := b.entries[id]
	if !ok || e.proxy != nil || !finite(x, y) || spaceLocked(b.space) {
		return errors.New("collisioncp: invalid teleport")
	}
	component, err := b.WorkerComponent(id)
	if err != nil {
		return err
	}
	if component.Jointed || component.Anchored || b.guardTeleport != nil && !b.guardTeleport(id) {
		return errors.New("collisioncp: cannot teleport a group member individually")
	}
	if e.dynamic {
		e.body.SetPosition(cp.Vector{X: x, Y: y})
		e.body.EachShape(b.markDirty)
		e.teleported = true
		b.entries[id] = e
	} else {
		b.Update(id, x, y)
	}
	return nil
}

// TakeBodyTeleport consumes the current dynamic registration's teleport
// notification. The server applies it to the pose returned by ReadBack.
func (b *CpBackend) TakeBodyTeleport(id int64) bool {
	e := b.entries[id]
	if !e.teleported {
		return false
	}
	e.teleported = false
	b.entries[id] = e
	return true
}
