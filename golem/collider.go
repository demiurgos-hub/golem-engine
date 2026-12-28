package golem

import (
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
)

// ColliderProvider is implemented by entities that expose a 2D schema-declared
// (or hand-written) collider. CreateEntity registers the shape on the
// CollisionLayers of the entity's space when one is configured (typically via
// generated Runtime.EnableCollision or EnableSpaceCollision), and MoveToSpace
// moves it between spaces.
//
// Wrapper types that embed a generated Synced* inherit Collider(); overriding
// it intentionally replaces the schema shape for that wrapper.
type ColliderProvider interface {
	Collider() (shape CollisionShape, layer string, trigger bool)
}

// ColliderProvider3D is implemented by entities that expose a 3D schema-declared
// (or hand-written) collider. CreateEntity registers the shape on the
// CollisionLayers3D of the entity's space when one is configured (typically via
// generated Runtime.EnableCollision3D or EnableSpaceCollision3D).
//
// Wrapper types that embed a generated Synced* inherit Collider3D(); overriding
// it intentionally replaces the schema shape for that wrapper.
type ColliderProvider3D interface {
	Collider3D() (shape CollisionShape3D, layer string, trigger bool)
}

// MustCollisionBackend panics when backend is nil, including a typed nil such
// as a nil backend pointer. Generated EnableCollision calls this before
// configuring Layers so a nil backend cannot install a half-configured helper
// on the Server. The panic preserves the convenient no-error EnableCollision
// API.
func MustCollisionBackend(backend CollisionBackend) {
	if nilService(backend) {
		panic("golem: EnableCollision: backend must be non-nil")
	}
}

// MustCollisionBackend3D panics when backend is nil or a typed nil. Generated
// EnableCollision3D calls this before configuring Layers3D so a nil backend
// cannot install a half-configured helper on the Server.
func MustCollisionBackend3D(backend CollisionBackend3D) {
	if nilService(backend) {
		panic("golem: EnableCollision3D: backend must be non-nil")
	}
}

// SetCollisionLayers stores space 0's 2D named-layer helper used for automatic
// ColliderProvider registration in CreateEntity / removal in DeleteEntity.
// Space(id).SetCollisionLayers configures other spaces.
// A nil helper disables automatic registration without panicking.
//
// Call before spawning or restoring collidable entities (for example before
// Runtime.LoadSnapshot). EnableCollision generated helpers set this after
// binding the backend. Panics when l already serves another space, or when
// the backend l is bound to serves another space (as its backend or bound to
// its helper): each space needs its own helper and backend. The bound backend
// has the same partitioning requirements as SetCollisionBackend.
func (s *Server) SetCollisionLayers(l *collision.Layers) {
	s.mustLayersUnshared("SetCollisionLayers", 0, l)
	s.space0.layers = l
}

// SetCollisionLayers3D stores space 0's 3D named-layer helper used for automatic
// ColliderProvider3D registration. A nil helper disables automatic registration
// without panicking. Call before spawning or restoring collidable 3D entities.
// Panics when l, or the backend it is bound to, already serves another space.
// The bound backend has the same partitioning requirements as SetCollision3DBackend.
func (s *Server) SetCollisionLayers3D(l *collision3d.Layers) {
	s.mustLayers3DUnshared("SetCollisionLayers3D", 0, l)
	s.space0.layers3D = l
}

// SetCollisionBackend attaches a 2D collision backend to this space. Each tick
// the space's backend receives only the positions of the space's entities, and
// its contacts join the other spaces' contacts in one OnContact call and one
// per-entity contact event pass. Space(0).SetCollisionBackend is
// Server.SetCollisionBackend. Call before Run or on the tick goroutine (not
// enforced). Panics when b already serves another space, as its backend or
// bound to its layer helper; installing it again in this space is allowed, and
// a space that cleared it with nil releases it. A typed nil (such as a nil
// backend pointer) is treated as nil. Server.SetCollisionBackend describes
// partitioning requirements and failures during Run.
func (sp *Space) SetCollisionBackend(b CollisionBackend) {
	if nilService(b) {
		b = nil
	}
	if b == nil && sp.srv.runtime(sp.id) == nil {
		return
	}
	sp.srv.mustBackendUnshared("Space.SetCollisionBackend", "collision backend", sp.id, b, collisionOf, layersBackendOf)
	sp.srv.ensureRuntime(sp.id).collision = b
}

// CollisionBackend returns this space's 2D collision backend, or nil when the
// space has none. Space(0).CollisionBackend is Server.CollisionBackend. It is
// read-only access for game code that registers its own shapes, such as a
// SpaceTransfer.MoveShapes hook, and never creates the space's runtime. Call
// on the tick goroutine or before Run.
func (sp *Space) CollisionBackend() CollisionBackend {
	if rt := sp.srv.runtime(sp.id); rt != nil {
		return rt.collision
	}
	return nil
}

// CollisionBackend3D returns this space's 3D collision backend, or nil, like
// CollisionBackend.
func (sp *Space) CollisionBackend3D() CollisionBackend3D {
	if rt := sp.srv.runtime(sp.id); rt != nil {
		return rt.collision3D
	}
	return nil
}

// SetCollision3DBackend attaches a 3D collision backend to this space, with the
// same per-space update and merged OnContact3D semantics as
// SetCollisionBackend. Call before Run or on the tick goroutine (not
// enforced). Panics when b already serves another space, as its backend or
// bound to its layer helper. A typed nil is treated as nil. See
// Server.SetCollision3DBackend for partitioning requirements.
func (sp *Space) SetCollision3DBackend(b CollisionBackend3D) {
	if nilService(b) {
		b = nil
	}
	if b == nil && sp.srv.runtime(sp.id) == nil {
		return
	}
	sp.srv.mustBackendUnshared("Space.SetCollision3DBackend", "3D collision backend", sp.id, b, collision3DOf, layers3DBackendOf)
	sp.srv.ensureRuntime(sp.id).collision3D = b
}

// SetCollisionLayers stores this space's 2D named-layer helper. Entities
// created in the space, or moved into it with MoveToSpace, register their
// ColliderProvider shape on it; a nil helper disables registration in this
// space. Bind it to this space's backend. Call before spawning or restoring
// collidable entities in the space, before Run or on the tick goroutine (not
// enforced). Panics when l already serves another space, or when the backend
// l is bound to serves another space (as its backend or bound to its helper).
// The bound backend has the same partitioning requirements as SetCollisionBackend.
func (sp *Space) SetCollisionLayers(l *collision.Layers) {
	if l == nil && sp.srv.runtime(sp.id) == nil {
		return
	}
	sp.srv.mustLayersUnshared("Space.SetCollisionLayers", sp.id, l)
	sp.srv.ensureRuntime(sp.id).layers = l
}

// SetCollisionLayers3D stores this space's 3D named-layer helper for
// ColliderProvider3D registration, like SetCollisionLayers. Panics when l, or
// the backend it is bound to, already serves another space. The bound backend
// has the same partitioning requirements as SetCollision3DBackend.
func (sp *Space) SetCollisionLayers3D(l *collision3d.Layers) {
	if l == nil && sp.srv.runtime(sp.id) == nil {
		return
	}
	sp.srv.mustLayers3DUnshared("Space.SetCollisionLayers3D", sp.id, l)
	sp.srv.ensureRuntime(sp.id).layers3D = l
}
