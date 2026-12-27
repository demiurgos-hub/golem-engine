package registry

// Entity is the interface that all generated synced entity types implement.
// It provides identity, type information, spatial position, and serialized
// state access for use by the registry, tick loop, and interest management.
type Entity interface {
	EntityID() int64
	TypeName() string

	// Position returns the entity's current 2D world-space coordinates.
	// Used by the interest system for 2D spatial queries and as the fallback
	// projection for entities that do not implement Spatial3DEntity.
	Position() (x, y float32)

	// IsGlobal reports whether this entity is always replicated to every
	// client regardless of field-of-interest distance checks.
	IsGlobal() bool

	// FlushUpdate returns a serialized EntityUpdate proto containing only the
	// fields that changed since the last flush. Returns nil if nothing changed.
	FlushUpdate() ([]byte, error)

	// FullUpdate returns a serialized EntityUpdate proto containing a complete
	// state snapshot. Used when a client needs the current world state.
	FullUpdate() ([]byte, error)
}

// StateRevisioner is optionally implemented by entities that expose a monotonic
// state revision for stale update rejection on clients.
type StateRevisioner interface {
	StateRevision() uint64
}

// StateRevisionBumper is optionally implemented by entities whose state
// revision can advance without a field change. golem.Server.SetOwner calls it
// when an entity's owner changes, so the owner or public full state sent for
// the new ownership carries a newer revision than any record serialized for
// the previous view, and clients reject such late records as stale.
// Implementations must be safe for concurrent use with their setters and must
// not mark any field dirty.
type StateRevisionBumper interface {
	BumpStateRevision()
}

// ReplicationDeltaEntity is optionally implemented by generated entities that
// can remarshal selected current fields for ACK-aware eventual replication.
type ReplicationDeltaEntity interface {
	LastFlushMask() uint64
	MarshalDeltaMask(mask uint64) ([]byte, error)
}

// CompactReplicationDeltaEntity is optionally implemented by generated entities
// that can marshal selected current fields without EntityUpdate wrappers.
type CompactReplicationDeltaEntity interface {
	LastFlushMask() uint64
	MarshalCompactDeltaMask(mask uint64) ([]byte, error)
}

// OwnerScopedEntity is optionally implemented by entities that have
// visibility: owner vars. PublicFullUpdate omits those fields (including
// sync: once); PublicReplicationMask clears owner-only tick bits from a
// flush/retry mask so non-owners receive redacted deltas. Custom entities
// that implement this interface must keep both methods consistent.
// Entities without this interface retain authoritative FullUpdate / mask
// behavior for every recipient.
type OwnerScopedEntity interface {
	PublicFullUpdate() ([]byte, error)
	PublicReplicationMask(mask uint64) uint64
}

// PublicFlushEntity is an OwnerScopedEntity that keeps both encodings of its
// last FlushUpdate result. Recipients share one frame when they are equal. An
// empty result means that nothing public changed.
type PublicFlushEntity interface {
	PublicFlushUpdate() []byte
}

// Ticker is optionally implemented by entities that need per-tick update logic.
// The registry dispatches Tick for every Ticker before the user's OnTick callback.
type Ticker interface {
	Tick(dt float64)
}

// Spawner is optionally implemented by entities that need to run logic
// when added to the registry.
type Spawner interface {
	OnSpawn()
}

// Remover is optionally implemented by entities that need to run logic
// when removed from the registry.
type Remover interface {
	OnRemove()
}

// PositionWriter is optionally implemented by entities whose position can be
// overwritten by an external system such as a physics or collision backend.
// All generated Synced* types implement this automatically via SetPosition.
type PositionWriter interface {
	SetPosition(x, y float32)
}

// FixedGlobalEntity marks an entity whose IsGlobal result cannot change while
// it is published. Position scans can then skip that check, as they do for
// generated entities.
type FixedGlobalEntity interface {
	FixedGlobal()
}

// Spatial3DEntity is optionally implemented by entities that expose a 3D
// position. Generated 3D Synced* types implement it automatically. The Y axis
// is vertical; systems that need a horizontal projection use X/Z.
type Spatial3DEntity interface {
	Position3D() (x, y, z float32)
}

// Position3DWriter is optionally implemented by entities whose 3D position can
// be overwritten by an external system such as a 3D collision backend.
type Position3DWriter interface {
	SetPosition3D(x, y, z float32)
}

// EntityIDSetter is optionally implemented by entities that allow their ID to
// be assigned after construction. All generated Synced* types implement this.
// CreateEntity calls SetEntityID when an entity is constructed with no ID (0).
type EntityIDSetter interface {
	SetEntityID(int64)
}

// DirectFlushEntity is optionally implemented by generated Synced* entities to
// append serialized EntityUpdate deltas directly into a caller-supplied buffer
// without intermediate struct or slice allocations.
//
// Golem_DirectFlushSelf returns the concrete *Synced* receiver so the registry
// enables direct flushing only when the registered entity IS that concrete
// type (not an embedding wrapper that may override FlushUpdate).
type DirectFlushEntity interface {
	Golem_DirectFlushSelf() any
	Golem_AppendFlushUpdate(dst []byte, queued *DirtyHandle) (out []byte, mask uint64, err error)
	Golem_AppendDeltaMask(dst []byte, mask uint64) (out []byte, err error)
}

// DirectCompactFlushEntity is optionally implemented by generated Synced*
// entities to append compact datagram delta records directly into a
// caller-supplied buffer without intermediate delta struct or slice allocations.
//
// Golem_DirectFlushSelf returns the concrete *Synced* receiver so the registry
// enables direct compact flushing only when the registered entity IS that
// concrete type (not an embedding wrapper that may override FlushUpdate or
// MarshalCompactDeltaMask).
type DirectCompactFlushEntity interface {
	Golem_DirectFlushSelf() any
	Golem_AppendCompactFlushUpdate(dst []byte, queued *DirtyHandle) (out []byte, mask uint64, err error)
	Golem_AppendCompactDeltaMask(dst []byte, mask uint64) (out []byte, err error)
}
