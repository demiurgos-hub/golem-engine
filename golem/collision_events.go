package golem

import "github.com/demiurgos-hub/golem-engine/golem/collision"

// TriggerEnter is optionally implemented by entities that want to be notified
// when another entity's trigger shape begins overlapping their shape.
// other is the entity that entered; it may be nil if that entity was removed
// in the same tick.
type TriggerEnter interface {
	OnTriggerEnter(other Entity)
}

// TriggerStay is optionally implemented by entities that want to be notified
// every tick while another entity's trigger shape continues to overlap theirs.
// other may be nil if the other entity was removed in the same tick.
type TriggerStay interface {
	OnTriggerStay(other Entity)
}

// TriggerExit is optionally implemented by entities that want to be notified
// when another entity's trigger shape stops overlapping their shape.
// other may be nil if the other entity was removed and is no longer in the registry.
type TriggerExit interface {
	OnTriggerExit(other Entity)
}

// CollisionEnter is optionally implemented by entities that want to be notified
// when a solid collision with another entity begins.
// normal is a unit vector pointing away from other (the push direction for the receiver).
// Contact.Normal from the backend points away from the other entity toward the receiver,
// and is negated for the B side so both entities always receive "away from the other".
// other may be nil if the other entity was removed in the same tick.
type CollisionEnter interface {
	OnCollisionEnter(other Entity, normal CollisionVec2, depth float64)
}

// CollisionStay is optionally implemented by entities that want to be notified
// every tick while a solid collision with another entity persists.
// normal and depth carry the current frame's contact data.
// other may be nil if the other entity was removed in the same tick.
type CollisionStay interface {
	OnCollisionStay(other Entity, normal CollisionVec2, depth float64)
}

// CollisionExit is optionally implemented by entities that want to be notified
// when a solid collision with another entity ends.
// other may be nil if the other entity was removed and is no longer in the registry.
type CollisionExit interface {
	OnCollisionExit(other Entity)
}

// EnableContactEvents activates per-entity collision event dispatch for this server.
// When enabled, the tick loop tracks which entity pairs are overlapping each tick and
// calls OnTriggerEnter/Stay/Exit and OnCollisionEnter/Stay/Exit on entities that implement
// those interfaces. Only authoritative entities receive callbacks. A remote
// partner is a detached public projection, or nil if no longer visible. The
// receiver's history follows its lifetime across Worker handoffs. Enable
// events on every participating Worker. This requires a 2D backend to have any
// effect — without a backend, no contacts are produced and no events fire.
// Safe to call after Run has started; the tracking maps begin empty, so all
// currently-overlapping pairs fire as Enter on the next tick. Handlers run in
// the collision phase, where MoveToSpace returns an error wrapping
// physics3d.ErrBusy; a portal trigger moves its entity with Server.Post.
func (s *Server) EnableContactEvents() {
	s.contactEventsEnabled = true
	s.triggerPairs = make(contactPairs)
	s.solidPairs = make(contactPairs)
	if s.worker != nil {
		s.worker.contactIndex = nil
	}
}

// contactKey returns a canonical pair key with the smaller ID first so that
// {A,B} and {B,A} map to the same key.
func contactKey(a, b int64) [2]int64 {
	if a < b {
		return [2]int64{a, b}
	}
	return [2]int64{b, a}
}

// Capture the lifetimes before the raw callback or any transition callback
// can delete and recreate one of the endpoints under the same numeric ID.
func (s *Server) dispatchContactEvents(contacts []collision.Contact) {
	currentTrigger := make(map[contactPair]collision.Contact)
	currentSolid := make(map[contactPair]collision.Contact)
	for _, c := range contacts {
		key, valid := s.contactPair(c.A, c.B)
		if !valid {
			continue
		}
		if c.Depth == 0 {
			currentTrigger[key] = c
		} else {
			currentSolid[key] = c
		}
	}

	if s.onContact != nil && len(contacts) > 0 {
		s.onContact(contacts)
	}
	nextTrigger := s.dispatchPairTransitions(currentTrigger, &s.triggerPairs, emitTriggerContact)
	nextSolid := s.dispatchPairTransitions(currentSolid, &s.solidPairs, emitSolidContact)
	s.triggerPairs, s.solidPairs = nextTrigger, nextSolid
	if s.worker != nil {
		s.worker.contactIndex = nil
	}
}

type contactPhase uint8

const (
	contactEnter contactPhase = iota
	contactStay
	contactExit
)

// Read tracking through its field because callbacks can reset EnableContactEvents.
func (s *Server) dispatchPairTransitions(current map[contactPair]collision.Contact, previous *contactPairs, emit func(contactPhase, collision.Contact, Entity, Entity)) contactPairs {
	next := make(contactPairs, len(current))
	for key, c := range current {
		// Resolve both endpoints before either callback. Preserve the last
		// backend contact's order and the direction of its normal.
		a, b, local := s.contactEndpoints(key)
		if local == 0 {
			continue
		}
		next[key] = local
		known := (*previous)[key]
		if c.A == key[1].id {
			a, b = b, a
			local, known = local.reverse(), known.reverse()
		}
		if local&contactA != 0 {
			emit(known.phase(contactA), c, a, b)
		}
		if local&contactB != 0 {
			c.Normal = collision.Vec2{X: -c.Normal.X, Y: -c.Normal.Y}
			emit(known.phase(contactB), c, b, a)
		}
	}
	for key, known := range *previous {
		if _, active := current[key]; active {
			continue
		}
		a, b, local := s.contactEndpoints(key)
		if known&local&contactA != 0 {
			emit(contactExit, collision.Contact{}, a, b)
		}
		if known&local&contactB != 0 {
			emit(contactExit, collision.Contact{}, b, a)
		}
	}
	return next
}

func emitTriggerContact(phase contactPhase, _ collision.Contact, receiver, other Entity) {
	switch phase {
	case contactEnter:
		if h, ok := receiver.(TriggerEnter); ok {
			h.OnTriggerEnter(other)
		}
	case contactStay:
		if h, ok := receiver.(TriggerStay); ok {
			h.OnTriggerStay(other)
		}
	case contactExit:
		if h, ok := receiver.(TriggerExit); ok {
			h.OnTriggerExit(other)
		}
	}
}

func emitSolidContact(phase contactPhase, c collision.Contact, receiver, other Entity) {
	switch phase {
	case contactEnter:
		if h, ok := receiver.(CollisionEnter); ok {
			h.OnCollisionEnter(other, c.Normal, c.Depth)
		}
	case contactStay:
		if h, ok := receiver.(CollisionStay); ok {
			h.OnCollisionStay(other, c.Normal, c.Depth)
		}
	case contactExit:
		if h, ok := receiver.(CollisionExit); ok {
			h.OnCollisionExit(other)
		}
	}
}
