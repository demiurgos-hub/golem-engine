package box3d

import (
	"slices"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// WorkerContactCollider returns a live collider's effective owner and position
// in its body's transfer records. Both assembly and replica imports preserve
// this order. The index is local to the current geometry, not a live handle.
func (w *World) WorkerContactCollider(h p.ColliderHandle) (owner int64, index int, ok bool) {
	c := w.colliders[h]
	if c == nil {
		return 0, 0, false
	}
	b := w.bodies[c.desc.Body]
	owner = c.desc.Owner
	if owner == 0 {
		owner = b.desc.Owner
	}
	return owner, slices.Index(b.colliders, h), true
}

// WorkerContactAtStart reports whether an Enter in the accepted frame can
// continue a pre-handoff overlap. Continuous sensors report exact crossings.
// Discrete contacts first become observable at the first solver endpoint.
func (w *World) WorkerContactAtStart(e p.ContactEvent, paths []p.BodyPath) bool {
	if e.Pair.Kind == p.SensorContact && w.config.Continuous {
		return e.Fraction == 0
	}
	// All body paths share the native observations, with optional additional
	// zero-time projections. Motion boundaries can subdivide a fixed step.
	if len(paths) > 0 {
		for _, fraction := range paths[0].Fractions {
			if fraction > 0 {
				return e.Fraction <= fraction
			}
		}
	}
	return true
}

// RestoreWorkerRestingContact nominates a previously touching solid pair
// after Worker handoff. Only sleeping pairs with confirmed geometry can
// contribute a zero-force observation to the next frame.
func (w *World) RestoreWorkerRestingContact(a p.BodyHandle, slotA int, z p.BodyHandle, slotZ int) {
	left, right := w.bodies[a], w.bodies[z]
	if w.pending != nil || left == nil || right == nil || left == right ||
		slotA < 0 || slotA >= len(left.colliders) || slotZ < 0 || slotZ >= len(right.colliders) ||
		left.id.IsAwake() || right.id.IsAwake() {
		return
	}
	pair := p.ContactPair{A: left.colliders[slotA], B: right.colliders[slotZ], Kind: p.SolidContact}
	if pair.B.Index < pair.A.Index {
		pair.A, pair.B = pair.B, pair.A
	}
	if w.workerResting == nil {
		w.workerResting = make(map[p.ContactPair]p.ContactEvent)
	}
	w.workerResting[pair] = p.ContactEvent{}
}

func (w *World) sleepingPair(pair p.ContactPair) bool {
	a, z := w.colliders[pair.A], w.colliders[pair.B]
	return a != nil && z != nil && !w.bodies[a.desc.Body].id.IsAwake() && !w.bodies[z.desc.Body].id.IsAwake()
}

func (w *World) refreshWorkerRestingContacts() error {
	for pair := range w.workerResting {
		if !w.sleepingPair(pair) {
			delete(w.workerResting, pair)
			continue
		}
		event, touching, err := w.policyPairEndpoint(pair)
		if err != nil {
			return err
		}
		if touching {
			w.workerResting[pair] = event
		} else {
			delete(w.workerResting, pair)
		}
	}
	return nil
}

// SetOwner binds a previously unowned body to an entity. Collider owners that
// were inherited from that body follow the binding; explicit other owners remain.
// Metadata publishes immediately with a new revision and does not dirty geometry.
func (w *World) SetOwner(h p.BodyHandle, owner int64) error {
	if err := w.guard(); err != nil {
		return err
	}
	if owner < 0 {
		return p.ErrInvalid
	}
	v, err := w.findBody(h)
	if err != nil {
		return err
	}
	previous := v.desc.Owner
	v.desc.Owner = owner
	if v.desc.Mode != p.Static || owner != 0 {
		w.activeBodies[h] = struct{}{}
	} else {
		delete(w.activeBodies, h)
	}
	for _, ch := range v.colliders {
		c := w.colliders[ch]
		if c.desc.Owner == previous {
			c.desc.Owner = owner
		}
	}
	v.committed.Owner = owner
	w.sensorReplay.ready = false
	w.mutation++
	w.revision++
	return nil
}

var _ p.OwnerBinder = (*World)(nil)
