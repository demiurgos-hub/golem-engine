package box3d

import (
	"errors"
	"fmt"

	b "github.com/demiurgos-hub/box3d-go"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

type contactPolicy uint8

const (
	motionPolicyContact contactPolicy = iota + 1
	parkedContact                     // Waiting for the first moving solver observation.
	rebuildingContact                 // The one-sample allowance has been consumed.
)

func (c contactPolicy) fromParking() bool { return c == parkedContact || c == rebuildingContact }

func (w *World) policyContactCandidates(affected func(p.BodyHandle) bool) ([]p.ContactPair, error) {
	var pairs []p.ContactPair
	for _, event := range w.tracker.Current() {
		a, z := w.colliders[event.Pair.A], w.colliders[event.Pair.B]
		if event.Pair.Kind != p.SolidContact || a == nil || z == nil || !affected(a.desc.Body) && !affected(z.desc.Body) {
			continue
		}
		if _, _, err := w.policyPairEndpoint(event.Pair); err != nil {
			return nil, err
		}
		pairs = append(pairs, event.Pair)
	}
	return pairs, nil
}

func (w *World) policyPairEnabled(pair p.ContactPair) bool {
	a, z := w.colliders[pair.A], w.colliders[pair.B]
	if a == nil || z == nil {
		return false
	}
	for joint, other := range w.bodies[a.desc.Body].joints {
		if other == z.desc.Body && !w.joints[joint].desc.CollideConnected {
			return false
		}
	}
	return a.desc.Enabled && z.desc.Enabled && a.desc.Roles.Solid && z.desc.Roles.Solid &&
		w.bodies[a.desc.Body].id.IsEnabled() && w.bodies[z.desc.Body].id.IsEnabled() && p.CollisionAllowed(a.desc.Filter, z.desc.Filter)
}

func (w *World) policyPairEndpoint(pair p.ContactPair) (p.ContactEvent, bool, error) {
	event := p.ContactEvent{Pair: pair}
	if !w.policyPairEnabled(pair) {
		return event, false, nil
	}
	a, z := w.colliders[pair.A], w.colliders[pair.B]
	event.OwnerA, event.OwnerB = a.desc.Owner, z.desc.Owner
	touching := false
	for _, x := range a.shapes {
		for _, y := range z.shapes {
			hit, valid := x.PairPenetration(y)
			if !valid {
				return event, false, fmt.Errorf("%w: policy contact geometry", p.ErrUnsupported)
			}
			if (hit.Touching || hit.Penetrating) && (!touching || hit.Depth > event.Depth) {
				touching = true
				event.Point, event.Normal, event.Depth = pp(hit.PointA), pv(hit.Normal), hit.Depth
			}
		}
	}
	return event, touching, nil
}

// A parked dynamic is temporarily kinematic in the solver. Its authored
// motion mode alone cannot tell us whether the solver can report this pair.
func (w *World) solverPair(pair p.ContactPair) bool {
	return w.bodies[w.colliders[pair.A].desc.Body].id.GetType() == b.DynamicBody ||
		w.bodies[w.colliders[pair.B].desc.Body].id.GetType() == b.DynamicBody
}

type contactMotion func(p.ColliderHandle, *collider) ColliderMotion

// An accepted support may have a small solver gap. Repeating an exact
// overlap query on unmoved geometry would discard that support. Parked
// guards cannot move, even if the solver renormalizes their rotation.
func (s *motionContactState) retainSupport(w *World, pair p.ContactPair, current map[p.ContactPair]p.ContactEvent, motion contactMotion) (p.ContactEvent, bool) {
	event, ok := current[pair]
	if !ok || s.policy[pair] != parkedContact {
		return event, false
	}
	var moved bool
	var delta [2]p.Vec3
	for i, h := range [...]p.ColliderHandle{pair.A, pair.B} {
		c := w.colliders[h]
		if w.bodies[c.desc.Body].contactEdit == w.lastFrame {
			return event, false
		}
		if !w.parked[p.Handle(h)] {
			m := motion(h, c)
			if m.Start != m.End {
				moved = true
				local := m.Start.Rotation.Conjugate().Rotate(event.Point.Sub(m.Start.Position))
				delta[i] = m.End.Transform(local).Sub(event.Point)
			}
		}
	}
	if moved {
		// Changing type destroys the solver manifold. Allow one observation
		// to rebuild it only if the old witnesses are closing within solver
		// slop. Never extend a separating contact or start a new one.
		if !w.solverPair(pair) {
			return event, false
		}
		s.policy[pair] = rebuildingContact
		relative := delta[1].Sub(delta[0])
		if relative.Dot(event.Normal) >= 0 || relative.Length() > b.LinearSlop() {
			return event, false
		}
	}
	event.OwnerA, event.OwnerB = w.colliders[pair.A].desc.Owner, w.colliders[pair.B].desc.Owner
	event.Force = p.Vec3{}
	return event, true
}

func (s *motionContactState) policyEndpoint(w *World, values []p.ContactEvent, current map[p.ContactPair]p.ContactEvent, motion contactMotion) ([]p.ContactEvent, error) {
	for pair := range s.policy {
		if !w.policyPairEnabled(pair) {
			continue
		}
		found := false
		for _, v := range values {
			if v.Pair == pair {
				found = true
				break
			}
		}
		if found {
			continue
		}
		if event, held := s.retainSupport(w, pair, current, motion); held {
			values = append(values, event)
			continue
		}
		event, touching, err := w.policyPairEndpoint(pair)
		if err != nil {
			return nil, err
		}
		if touching {
			values = append(values, event)
		}
	}
	return values, nil
}

// A sweep is optional timing information for a parked solid. Never use a
// partial list of intervals or infer separation from a failed calculation.
// Explicit motion policies still require the complete trajectory.
func (w *World) policySweep(ma, mz ColliderMotion, parked bool, buf []ContactInterval) (intervals []ContactInterval, sampleOnly bool, err error) {
	rotating := ma.Start.Rotation != ma.End.Rotation || mz.Start.Rotation != mz.End.Rotation
	pair := p.ContactPair{A: ma.Collider, B: mz.Collider, Kind: p.SolidContact}
	if parked && (rotating || w.solverPair(pair)) {
		return nil, true, nil
	}
	r, err := w.ColliderMotionIntervals(ma, mz, .00001, buf)
	if err == nil && r.Incomplete && r.Total <= 16384 {
		buf = make([]ContactInterval, r.Total)
		r, err = w.ColliderMotionIntervals(ma, mz, .00001, buf)
	}
	if err != nil {
		if parked && (errors.Is(err, b.ErrMotionCastConvergence) || errors.Is(err, b.ErrMotionIntervalLimit)) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("physics3d: policy contact intervals incomplete: %w", err)
	}
	if r.Incomplete {
		if parked {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("%w: policy contact interval capacity", p.ErrUnsupported)
	}
	return buf[:r.Count], false, nil
}

func (s *motionContactState) policyBoundaries(w *World, motion contactMotion, current map[p.ContactPair]p.ContactEvent) ([]motionSensorBoundary, error) {
	var boundaries []motionSensorBoundary
	buf := make([]ContactInterval, 16)
	for pair, policy := range s.policy {
		event := p.ContactEvent{Pair: pair}
		if !w.policyPairEnabled(pair) {
			if old, ok := current[pair]; ok {
				boundaries = append(boundaries, motionSensorBoundary{0, false, old})
			}
			continue
		}
		if prior, held := s.retainSupport(w, pair, current, motion); held {
			current[pair] = prior
			continue
		}
		a, z := w.colliders[pair.A], w.colliders[pair.B]
		event.OwnerA, event.OwnerB = a.desc.Owner, z.desc.Owner
		ma, mz := motion(pair.A, a), motion(pair.B, z)
		intervals, sampleOnly, err := w.policySweep(ma, mz, policy.fromParking(), buf)
		if err != nil {
			return nil, err
		}
		if sampleOnly {
			// A later impact may already have moved the live bodies. Query
			// only the observed poses at the end of this sample.
			ma.Start, mz.Start = ma.End, mz.End
			hit, err := w.castColliderMotion(ma, mz, .00001, p.IncludeBackfaces)
			if err != nil {
				return nil, err
			}
			touching := hit.Touching || hit.Penetrating
			event.Point, event.Normal, event.Depth = hit.PointA, hit.Normal, hit.Depth
			if _, active := current[pair]; active != touching {
				boundaries = append(boundaries, motionSensorBoundary{1, touching, event})
			} else if touching {
				current[pair] = event
			}
			continue
		}
		buf = intervals[:cap(intervals)]
		if _, active := current[pair]; active && (len(intervals) == 0 || intervals[0].Enter.Fraction > 0) {
			boundaries = append(boundaries, motionSensorBoundary{0, false, event})
		}
		for _, interval := range intervals {
			enter, exit := event, event
			enter.Point, enter.Normal, enter.Depth = interval.Enter.PointA, interval.Enter.Normal, interval.Enter.Depth
			exit.Point, exit.Normal, exit.Depth = interval.Exit.PointA, interval.Exit.Normal, interval.Exit.Depth
			boundaries = append(boundaries, motionSensorBoundary{interval.Enter.Fraction, true, enter})
			if interval.Exit.Fraction < 1 {
				boundaries = append(boundaries, motionSensorBoundary{interval.Exit.Fraction, false, exit})
			}
			if len(boundaries) > 32768 {
				return nil, fmt.Errorf("physics3d: policy contact boundary limit")
			}
		}
	}
	return boundaries, nil
}

func (w *World) prunePolicyContacts() {
	for pair := range w.policyContacts {
		// Kinematic guards have no solver manifold with other kinematics.
		// Keep checking confirmed pairs through a real gap until resume.
		if w.tracker.Retains(pair) {
			continue
		}
		parked := w.parked[p.Handle(pair.A)] || w.parked[p.Handle(pair.B)]
		if !parked || !w.policyPairEnabled(pair) || w.solverPair(pair) {
			delete(w.policyContacts, pair)
		}
	}
	if len(w.policyContacts) == 0 {
		w.policyContacts = nil
	}
}

func (w *World) preserveContacts(contacts []p.ContactPair, policy contactPolicy) {
	if len(contacts) > 0 && w.policyContacts == nil {
		w.policyContacts = make(map[p.ContactPair]contactPolicy)
	}
	for _, pair := range contacts {
		if w.parked[p.Handle(pair.A)] || w.parked[p.Handle(pair.B)] {
			// A neighbour can change motion policy while the guard is parked.
			w.policyContacts[pair] = parkedContact
		} else {
			w.policyContacts[pair] = policy
		}
	}
}
