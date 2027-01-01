package registry

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
)

// FlushResult holds the per-tick output of FlushAll, categorised by lifecycle event.
// SpawnIDs[i] and DeltaIDs[i] correspond to Spawns[i] and Deltas[i] respectively,
// allowing the interest system to map serialized data back to entity IDs.
type FlushResult struct {
	MovementResets   []int64  // reset publications for existing entities, excluding spawns
	SpawnIDs         []int64  // entity IDs corresponding 1:1 with Spawns
	Spawns           [][]byte // FullUpdate for entities added since last flush
	DeltaIDs         []int64  // entity IDs corresponding 1:1 with Deltas
	Deltas           [][]byte // dirty updates, including full states for movement resets
	Removals         []int64  // IDs removed since last flush
	RemovalRevisions []uint64 // removal revisions corresponding 1:1 with Removals
	// Moves lists published entities whose space changed since the last flush,
	// one coalesced entry per entity in first-move order. Entities spawned or
	// removed in the same window and net no-op moves are omitted.
	Moves []SpaceMove
}

// StructEventKind identifies a single-space published entity change.
type StructEventKind uint8

const (
	// StructAdded records a newly published entity.
	StructAdded StructEventKind = iota + 1
	// StructRemoved records a deleted published entity.
	StructRemoved
)

// StructEvent records one published entity addition or deletion for
// incremental interest grid updates.
type StructEvent struct {
	Kind   StructEventKind
	ID     int64
	Entity Entity
}

const maxStructLog = 256

// FlushedDeltaMeta holds pointer-free offsets into the tick slab plus
// precomputed owner metadata so replication avoids GC write barriers and
// redundant lookups.
type FlushedDeltaMeta struct {
	ID           int64
	InterestSlot uint32
	AuthOff      uint32
	AuthLen      uint32
	PubOff       uint32
	PubLen       uint32
	HasOwnerDiff bool
	OwnerScoped  bool
	HasPub       bool
}

// Reset clears the slices in FlushResult while retaining backing capacity.
func (r *FlushResult) Reset() {
	r.MovementResets = r.MovementResets[:0]
	clear(r.Spawns)
	clear(r.Deltas)
	r.SpawnIDs = r.SpawnIDs[:0]
	r.Spawns = r.Spawns[:0]
	r.DeltaIDs = r.DeltaIDs[:0]
	r.Deltas = r.Deltas[:0]
	r.Removals = r.Removals[:0]
	r.RemovalRevisions = r.RemovalRevisions[:0]
	r.Moves = r.Moves[:0]
}

// Registry is a thread-safe container for all live entities in the game world.
// It tracks spawns and removals between flushes so the server can broadcast
// lifecycle events to connected clients. It also tracks entity ownership for
// command authority validation.
type Registry struct {
	mu             sync.RWMutex
	entities       map[int64]Entity
	published      []Entity      // dense slice of published entities for fast AppendAll
	publishedIdx   map[int64]int // entityID → index in published
	structVer      atomic.Uint64 // incremented on every published add/delete/replace/space-move
	structLogBase  uint64        // structVer immediately before structLog[0]
	structLog      []StructEvent // bounded incremental structural change log
	nonDirectCount atomic.Int64  // published entities that are NOT bare DirectFlushEntity reporters
	// tickers holds the published entities that implement Ticker, kept with
	// entities so TickAll visits only them.
	tickers map[int64]Ticker
	// reporters holds the handle of every published DirtyReporter that
	// accepted one, and dirty the handles to flush next. polled holds the other
	// published entities, which FlushAll polls; it stays nil, meaning all of
	// r.entities, until the first entity reports.
	reporters         map[int64]*DirtyHandle
	polled            map[int64]Entity
	dirty             dirtyQueue
	provisional       map[int64]Entity
	owners            map[int64]int64   // entityID → ownerSessionID
	spaces            map[int64]SpaceID // entityID → space; non-zero entries only
	spaceCount        atomic.Int64      // len(spaces), readable without the mutex
	moves             []SpaceMove       // pending moves since the last flush
	moveIndex         map[int64]int     // entityID → index in moves
	spawned           []Entity
	despawned         []int64
	despawnedRevision []uint64
	// incarnation identifies each lifetime of a published or provisional
	// entity ID: an ID deleted and registered again gets a new value, so
	// callers holding an ID across callbacks can tell a replacement apart
	// without comparing Entity values (which may be non-comparable).
	incarnation     map[int64]uint64
	nextIncarnation uint64
	// moveGen holds, for each published entity that changed space, the value
	// of the never-reused moveSeq at its latest move (SpaceMoveGeneration).
	// movedAny turns true at the first move and stays true, so readers skip
	// the lock while no entity ever moved.
	moveGen  map[int64]uint64
	moveSeq  uint64
	movedAny atomic.Bool
}

// NewRegistry creates an empty entity registry.
func NewRegistry() *Registry {
	return &Registry{
		entities:     make(map[int64]Entity),
		publishedIdx: make(map[int64]int),
		provisional:  make(map[int64]Entity),
		owners:       make(map[int64]int64),
		spaces:       make(map[int64]SpaceID),
		moveIndex:    make(map[int64]int),
		incarnation:  make(map[int64]uint64),
	}
}

// Add registers an unowned entity (e.g. NPC, world object) and marks it as newly spawned.
// If the entity implements Spawner, OnSpawn is called after insertion.
// Returns an error if the ID is already taken.
func (r *Registry) Add(e Entity) error {
	if err := r.AddWithoutSpawn(e); err != nil {
		return err
	}
	NotifySpawn(e)
	return nil
}

// AddOwned registers an entity with a session owner and marks it as newly spawned.
// The ownerSessionID is used by CommandRouter to validate authority on
// entity-targeted commands. If the entity implements Spawner, OnSpawn is called
// after insertion. Returns an error if the ID is already taken.
func (r *Registry) AddOwned(e Entity, ownerSessionID int64) error {
	if err := r.AddOwnedWithoutSpawn(e, ownerSessionID); err != nil {
		return err
	}
	NotifySpawn(e)
	return nil
}

// AddWithoutSpawn registers an unowned entity and marks it spawned for the next
// flush, but does not call OnSpawn. Server uses this to register colliders
// between successful insertion and the spawn hook.
func (r *Registry) AddWithoutSpawn(e Entity) error {
	return r.insert(0, e, 0, false)
}

// AddOwnedWithoutSpawn is AddOwned without calling OnSpawn.
func (r *Registry) AddOwnedWithoutSpawn(e Entity, ownerSessionID int64) error {
	return r.insert(0, e, ownerSessionID, true)
}

// AddWithoutSpawnIn is AddWithoutSpawn with the entity placed in space.
func (r *Registry) AddWithoutSpawnIn(space SpaceID, e Entity) error {
	return r.insert(space, e, 0, false)
}

// AddOwnedWithoutSpawnIn is AddOwnedWithoutSpawn with the entity placed in space.
func (r *Registry) AddOwnedWithoutSpawnIn(space SpaceID, e Entity, ownerSessionID int64) error {
	return r.insert(space, e, ownerSessionID, true)
}

func (r *Registry) insert(space SpaceID, e Entity, ownerSessionID int64, hasOwner bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := e.EntityID()
	if _, exists := r.entities[id]; exists {
		return fmt.Errorf("entity %d already registered", id)
	}
	if _, exists := r.provisional[id]; exists {
		return fmt.Errorf("entity %d is being prepared", id)
	}
	r.entities[id] = e
	r.trackPublishedLocked(id, e)
	if hasOwner {
		r.owners[id] = ownerSessionID
	}
	r.setSpaceLocked(id, space)
	r.assignIncarnationLocked(id)
	r.spawned = append(r.spawned, e)
	return nil
}

// assignIncarnationLocked gives id a new, never reused incarnation.
func (r *Registry) assignIncarnationLocked(id int64) {
	if r.incarnation == nil {
		r.incarnation = make(map[int64]uint64)
	}
	r.nextIncarnation++
	r.incarnation[id] = r.nextIncarnation
}

// Incarnation returns the lifetime counter of a published or provisional
// entity, or (0, false) when id is unknown. It is assigned on insertion
// (AddProvisional included, kept by CommitProvisional), reassigned for every
// entity ReplaceWithoutHooks installs and dropped on deletion, so an ID that
// is deleted and registered again never reports the same incarnation.
func (r *Registry) Incarnation(id int64) (uint64, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	inc, ok := r.incarnation[id]
	return inc, ok
}

// NotifySpawn renews any movement reset ID on registration, then calls OnSpawn
// when e implements Spawner. Worker handoffs preserve the lifetime and skip this.
func NotifySpawn(e Entity) {
	// A viewer can retain its slot across a same-tick delete and re-add.
	// The spawn full state consumes the reset without a second publication.
	if m, ok := e.(interface {
		MovementPublication
		ResetMovementInterpolation()
	}); ok {
		if _, reset, _ := m.Golem_MovementPublication(); reset != 0 {
			m.ResetMovementInterpolation()
		}
	}
	if s, ok := e.(Spawner); ok {
		s.OnSpawn()
	}
}

// Owner returns the session ID that owns the given entity.
// Returns (0, false) if the entity doesn't exist or has no owner.
func (r *Registry) Owner(entityID int64) (sessionID int64, owned bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	sid, ok := r.owners[entityID]
	return sid, ok
}

// SetOwner updates the owning session of an existing entity. Useful for
// transferring command authority on reconnect (new session ID for the same
// character). sessionID 0 clears ownership (entity becomes unowned).
// Returns false if the entity does not exist.
func (r *Registry) SetOwner(entityID, sessionID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entities[entityID] == nil && r.provisional[entityID] == nil {
		return false
	}
	if sessionID == 0 {
		delete(r.owners, entityID)
	} else {
		r.owners[entityID] = sessionID
	}
	return true
}

// DeleteEntity unregisters an entity by ID and records it for removal broadcast.
// Also cleans up any ownership, space and incarnation entry and drops a pending
// space move.
// If the entity implements Remover, OnRemove is called after deletion. No-op if
// the ID doesn't exist.
func (r *Registry) DeleteEntity(id int64) { r.remove(id, true, true) }

// Withdraw retires an entry without gameplay hooks. A view exit retains the
// last accepted revision so re-entry at that same revision stays possible.
// Pending spawns and structural history through that entry's addition are
// retired so a later flush or grid update cannot read a migrated entity.
func (r *Registry) Withdraw(id int64, exit bool) { r.remove(id, false, exit) }

func (r *Registry) remove(id int64, deleted, exit bool) {
	r.mu.Lock()
	if _, pending := r.provisional[id]; pending {
		delete(r.provisional, id)
		delete(r.owners, id)
		delete(r.incarnation, id)
		r.setSpaceLocked(id, 0)
		r.mu.Unlock()
		return
	}
	e, exists := r.entities[id]
	if exists {
		delete(r.entities, id)
		r.untrackPublishedLocked(id)
		delete(r.owners, id)
		delete(r.incarnation, id)
		delete(r.moveGen, id)
		r.setSpaceLocked(id, 0)
		r.dropMoveLocked(id)
		if !deleted {
			r.retirePendingLocked(id)
		}
		if exit {
			rev := removalRevision(e)
			if !deleted {
				rev--
			}
			r.despawned = append(r.despawned, id)
			r.despawnedRevision = append(r.despawnedRevision, rev)
		}
	}
	r.mu.Unlock()

	if exists && deleted {
		if rm, ok := e.(Remover); ok {
			rm.OnRemove()
		}
	}
}

// Earlier lifetimes can share the same pointer or ID. Keep the recent
// removal incremental, but make lagging readers reconcile from live state
// instead of following an old addition into another Worker's simulation.
func (r *Registry) retirePendingLocked(id int64) {
	r.spawned = slices.DeleteFunc(r.spawned, func(e Entity) bool { return e.EntityID() == id })
	for i := len(r.structLog) - 1; i >= 0; i-- {
		if ev := &r.structLog[i]; ev.ID == id && ev.Kind == StructAdded {
			r.structLog = slices.Delete(r.structLog, 0, i+1)
			r.structLogBase += uint64(i + 1)
			break
		}
	}
}

// Get returns a published or provisional entity by ID, or (nil, false).
func (r *Registry) Get(id int64) (Entity, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.getLocked(id)
}

func (r *Registry) getLocked(id int64) (Entity, bool) {
	e, ok := r.entities[id]
	if !ok {
		e, ok = r.provisional[id]
	}
	return e, ok
}

// OwnedEntity verifies that entityID is owned by expectedOwner and returns the
// published or provisional entity under a single read lock.
func (r *Registry) OwnedEntity(entityID, expectedOwner int64) (Entity, bool) {
	r.mu.RLock()
	owner, owned := r.owners[entityID]
	if !owned || owner != expectedOwner {
		r.mu.RUnlock()
		return nil, false
	}
	e, ok := r.getLocked(entityID)
	r.mu.RUnlock()
	return e, ok
}

// StructVersion returns a monotonic counter incremented on every published
// entity insertion, deletion, replacement, or space change. Lock-free.
func (r *Registry) StructVersion() uint64 {
	return r.structVer.Load()
}

// AllDirectReporters reports whether every currently published entity is a
// concrete generated DirectFlushEntity reporter. Lock-free.
func (r *Registry) AllDirectReporters() bool {
	return r.nonDirectCount.Load() == 0
}

func (r *Registry) recordStructEventLocked(ver uint64, ev StructEvent) {
	if len(r.structLog) >= maxStructLog {
		// Drop the oldest half so incremental consumers stay covered across normal ticks.
		half := len(r.structLog) / 2
		copy(r.structLog, r.structLog[half:])
		clear(r.structLog[len(r.structLog)-half:])
		r.structLog = r.structLog[:len(r.structLog)-half]
		r.structLogBase += uint64(half)
	}
	if len(r.structLog) == 0 {
		r.structLogBase = ver - 1
	}
	r.structLog = append(r.structLog, ev)
}

func (r *Registry) resetStructLogLocked(ver uint64) {
	clear(r.structLog)
	r.structLog = r.structLog[:0]
	r.structLogBase = ver
}

// ReadStructEvents appends structural changes since sinceVer into dst and
// returns the extended slice, the current structural version, and whether the
// bounded log covered the full interval since sinceVer.
func (r *Registry) ReadStructEvents(sinceVer uint64, dst []StructEvent) ([]StructEvent, uint64, bool) {
	r.mu.RLock()
	ver := r.structVer.Load()
	if sinceVer == ver {
		r.mu.RUnlock()
		return dst, ver, true
	}
	if sinceVer < r.structLogBase || sinceVer > ver {
		r.mu.RUnlock()
		return dst, ver, false
	}
	start := int(sinceVer - r.structLogBase)
	if start > len(r.structLog) {
		r.mu.RUnlock()
		return dst, ver, false
	}
	dst = append(dst, r.structLog[start:]...)
	r.mu.RUnlock()
	return dst, ver, true
}

// Len returns the number of published entities, excluding provisional entries.
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.entities)
}

// All returns a snapshot slice of published entities, excluding provisional entries.
// Safe to call from the tick goroutine for interest-management grid updates.
func (r *Registry) All() []Entity {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Entity, len(r.published))
	copy(out, r.published)
	return out
}

// AppendAll appends every published entity to dst, excluding provisional
// entries, and returns the extended slice; callers can reuse dst between
// calls to avoid allocating.
func (r *Registry) AppendAll(dst []Entity) []Entity {
	r.mu.RLock()
	dst = append(dst, r.published...)
	r.mu.RUnlock()
	return dst
}

// TickAll calls Tick(dt) on every entity that implements Ticker.
// The tickers are snapshotted under a read-lock; individual Tick calls
// run outside the lock so they may safely call Add/Remove on the registry.
// Entities without Tick cost nothing: the registry keeps the tickers apart.
func (r *Registry) TickAll(dt float64) {
	r.mu.RLock()
	if len(r.tickers) == 0 {
		r.mu.RUnlock()
		return
	}
	tickers := make([]Ticker, 0, len(r.tickers))
	for _, t := range r.tickers {
		tickers = append(tickers, t)
	}
	r.mu.RUnlock()
	for _, t := range tickers {
		t.Tick(dt)
	}
}

// trackTickerLocked records a published entity that implements Ticker.
// Caller holds r.mu.
func (r *Registry) trackTickerLocked(id int64, e Entity) {
	if t, ok := e.(Ticker); ok {
		if r.tickers == nil {
			r.tickers = make(map[int64]Ticker)
		}
		r.tickers[id] = t
	}
}

// FlushAll collects all pending lifecycle events, space moves and dirty-field
// deltas into a FlushResult, then resets the tracking state.
// The returned removal IDs and revisions remain valid across later deletions.
// Spawned entities get FullUpdate (skipping FlushUpdate to avoid redundancy).
// Pre-existing entities get FlushUpdate, with wrapper movement resets resolved
// through FullUpdate. DirtyReporter entities are only asked when needed.
func (r *Registry) FlushAll() (FlushResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var result FlushResult

	// Left nil, which reads as empty, on a tick without spawns.
	var spawnedIDs map[int64]bool
	if len(r.spawned) > 0 {
		spawnedIDs = make(map[int64]bool, len(r.spawned))
	}
	for _, e := range r.spawned {
		id := e.EntityID()
		spawnedIDs[id] = true
		data, err := spawnFull(e)
		if err != nil {
			return result, fmt.Errorf("spawning entity %d (%s): %w", id, e.TypeName(), err)
		}
		result.SpawnIDs = append(result.SpawnIDs, id)
		result.Spawns = append(result.Spawns, data)
	}

	polled := r.entities
	if r.polled != nil {
		polled = r.polled
	}
	for _, e := range polled {
		id := e.EntityID()
		if spawnedIDs[id] {
			continue
		}
		data, err := result.flushStream(e, id)
		if err != nil {
			return result, flushError(id, e, err)
		}
		if data != nil {
			result.DeltaIDs = append(result.DeltaIDs, id)
			result.Deltas = append(result.Deltas, data)
		}
	}
	if len(r.reporters) != 0 {
		if err := r.flushReportersLocked(&result, spawnedIDs); err != nil {
			return result, err
		}
	}

	r.finishFlushLocked(&result, spawnedIDs)
	return result, nil
}

// finishFlushLocked snapshots lifecycle changes only after every encoder
// has succeeded. The registry may receive more deletions during callbacks.
func (r *Registry) finishFlushLocked(result *FlushResult, spawnedIDs map[int64]bool) {
	result.Removals = append(result.Removals, r.despawned...)
	result.RemovalRevisions = append(result.RemovalRevisions, r.despawnedRevision...)
	for _, m := range r.moves {
		// A spawn already carries the final space; deletions leave tombstones.
		if m.From != m.To && !spawnedIDs[m.ID] {
			result.Moves = append(result.Moves, m)
		}
	}

	r.resetMovesLocked()
	clear(r.spawned)
	r.spawned = r.spawned[:0]
	r.despawned = r.despawned[:0]
	r.despawnedRevision = r.despawnedRevision[:0]
}

// FlushAllWrappedInto is FlushAll writing into caller-reused FlushResult,
// byte slab, and optional direct slot-indexed SlotDeltaHot/SlotDeltaOwner
// arrays. When wrapField > 0, delta payloads are framed directly in the slab
// with a protobuf ServerMessage field header. When slotHot != nil, bound
// entities write directly to slotHot[slot] (and slotOwner[slot] only when
// owner-redaction applies), leaving metaOut empty in steady state. The
// caller must provide a zeroed slotHot slice for each tick.
func (r *Registry) FlushAllWrappedInto(
	result *FlushResult,
	slab []byte,
	wrapField int,
	populateDeltas bool,
	slotHot []SlotDeltaHot,
	slotOwner []SlotDeltaOwner,
	metaOut []FlushedDeltaMeta,
) ([]byte, []FlushedDeltaMeta, int, error) {
	result.Reset()
	metaOut = metaOut[:0]

	r.mu.Lock()
	defer r.mu.Unlock()

	var spawnedIDs map[int64]bool
	if len(r.spawned) > 0 {
		spawnedIDs = make(map[int64]bool, len(r.spawned))
	}
	for _, e := range r.spawned {
		id := e.EntityID()
		spawnedIDs[id] = true
		data, err := spawnFull(e)
		if err != nil {
			return slab, metaOut, 0, fmt.Errorf("spawning entity %d (%s): %w", id, e.TypeName(), err)
		}
		result.SpawnIDs = append(result.SpawnIDs, id)
		result.Spawns = append(result.Spawns, data)
	}

	flushedCount := 0
	polled := r.entities
	if r.polled != nil {
		polled = r.polled
	}
	for _, e := range polled {
		id := e.EntityID()
		if spawnedIDs != nil && spawnedIDs[id] {
			continue
		}
		data, err := result.flushStream(e, id)
		if err != nil {
			return slab, metaOut, flushedCount, flushError(id, e, err)
		}
		if data != nil {
			var authOff, authLen, pubOff, pubLen uint32
			var hasOwnerDiff, hasPub bool
			slab, authOff, authLen, pubOff, pubLen, hasOwnerDiff, hasPub, err = r.preparePolledDeltaLocked(id, e, data, slab, wrapField)
			if err != nil {
				return slab, metaOut, flushedCount, flushError(id, e, err)
			}
			_, ownerScoped := e.(OwnerScopedEntity)
			if populateDeltas {
				result.DeltaIDs = append(result.DeltaIDs, id)
				result.Deltas = append(result.Deltas, data)
			}
			flushedCount++
			metaOut = append(metaOut, FlushedDeltaMeta{
				ID:           id,
				InterestSlot: unboundInterestSlot,
				AuthOff:      authOff,
				AuthLen:      authLen,
				PubOff:       pubOff,
				PubLen:       pubLen,
				HasOwnerDiff: hasOwnerDiff,
				OwnerScoped:  ownerScoped,
				HasPub:       hasPub,
			})
		}
	}
	if len(r.reporters) != 0 {
		var repCount int
		var err error
		slab, metaOut, repCount, err = r.flushReportersWrappedLocked(result, spawnedIDs, slab, wrapField, populateDeltas, slotHot, slotOwner, metaOut)
		flushedCount += repCount
		if err != nil {
			return slab, metaOut, flushedCount, err
		}
	}

	r.finishFlushLocked(result, spawnedIDs)
	return slab, metaOut, flushedCount, nil
}

// FlushAllCompactInto flushes dirty entities directly into a compact datagram
// byte slab (each record prefixed with its 4-byte big-endian length) and writes
// slot descriptors into slotHot/slotOwner stamped with tickGen. Spawns and
// removals populate result as in FlushAllWrappedInto. Non-direct entities,
// oversized records, and unbound slots are flagged for fallback without losing
// FlushUpdate semantics.
func (r *Registry) FlushAllCompactInto(
	result *FlushResult,
	slab []byte,
	maxPayloadBytes int,
	populateDeltaIDs bool,
	tickGen uint32,
	slotHot []SlotCompactHot,
	slotOwner []SlotCompactOwner,
	metaOut []FlushedCompactMeta,
) ([]byte, []FlushedCompactMeta, int, error) {
	return r.FlushAllCompactAt(result, slab, maxPayloadBytes, populateDeltaIDs, tickGen, slotHot, slotOwner, metaOut, 0)
}

// FlushAllCompactAt also stamps the otherwise unused high half of compact
// frame lengths with the sample age relative to batchTick when nonzero.
func (r *Registry) FlushAllCompactAt(
	result *FlushResult,
	slab []byte,
	maxPayloadBytes int,
	populateDeltaIDs bool,
	tickGen uint32,
	slotHot []SlotCompactHot,
	slotOwner []SlotCompactOwner,
	metaOut []FlushedCompactMeta, batchTick uint64,
) ([]byte, []FlushedCompactMeta, int, error) {
	result.Reset()
	metaOut = metaOut[:0]

	r.mu.Lock()
	defer r.mu.Unlock()

	var spawnedIDs map[int64]bool
	if len(r.spawned) > 0 {
		spawnedIDs = make(map[int64]bool, len(r.spawned))
	}
	for _, e := range r.spawned {
		id := e.EntityID()
		spawnedIDs[id] = true
		data, err := spawnFull(e)
		if err != nil {
			return slab, metaOut, 0, fmt.Errorf("spawning entity %d (%s): %w", id, e.TypeName(), err)
		}
		result.SpawnIDs = append(result.SpawnIDs, id)
		result.Spawns = append(result.Spawns, data)
	}

	flushedCount := 0
	polled := r.entities
	if r.polled != nil {
		polled = r.polled
	}
	for _, e := range polled {
		id := e.EntityID()
		if spawnedIDs != nil && spawnedIDs[id] {
			continue
		}
		data, err := e.FlushUpdate()
		if err != nil {
			return slab, metaOut, flushedCount, flushError(id, e, err)
		}
		if data != nil {
			result.recordReset(e, id)
			mask := compactFallbackMask(e)
			if populateDeltaIDs {
				result.DeltaIDs = append(result.DeltaIDs, id)
			}
			flushedCount++
			metaOut = append(metaOut, FlushedCompactMeta{
				ID:           id,
				Mask:         mask,
				InterestSlot: unboundInterestSlot,
				Fallback:     true,
			})
		}
	}
	if len(r.reporters) != 0 {
		var repCount int
		var err error
		slab, metaOut, repCount, err = r.flushReportersCompactLocked(result, spawnedIDs, slab, maxPayloadBytes, populateDeltaIDs, tickGen, slotHot, slotOwner, metaOut, batchTick)
		flushedCount += repCount
		if err != nil {
			return slab, metaOut, flushedCount, err
		}
	}

	r.finishFlushLocked(result, spawnedIDs)
	return slab, metaOut, flushedCount, nil
}

func flushError(id int64, e Entity, err error) error {
	return fmt.Errorf("flushing entity %d (%s): %w", id, e.TypeName(), err)
}

// PendingRemovalRevision returns the first deletion revision for id
// queued since the last successful flush. It does not consume the removal.
func (r *Registry) PendingRemovalRevision(id int64) (uint64, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.pendingRemovalRevisionLocked(id)
}

func (r *Registry) pendingRemovalRevisionLocked(id int64) (uint64, bool) {
	for i, removed := range r.despawned {
		if removed == id {
			return r.despawnedRevision[i], true
		}
	}
	return 0, false
}

// ExitRevision resolves an exit for the entity known at the last flush.
// Its first pending deletion takes precedence over any replacement with the
// same ID. Otherwise the live revision is used, or zero when unavailable.
func (r *Registry) ExitRevision(id int64) uint64 {
	r.mu.RLock()
	if rev, ok := r.pendingRemovalRevisionLocked(id); ok {
		r.mu.RUnlock()
		return rev
	}
	e, _ := r.getLocked(id)
	r.mu.RUnlock()
	if state, ok := e.(StateRevisioner); ok {
		return state.StateRevision()
	}
	return 0
}

func removalRevision(e Entity) uint64 {
	if r, ok := e.(StateRevisioner); ok {
		return r.StateRevision() + 1
	}
	return 1
}

// SnapshotAll returns a full-state update for every registered entity.
// Used to send the entire world state to a newly connected client.
func (r *Registry) SnapshotAll() ([][]byte, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	updates := make([][]byte, 0, len(r.entities))
	for _, e := range r.entities {
		data, err := ReplicationFull(e, false)
		if err != nil {
			return nil, fmt.Errorf("snapshotting entity %d (%s): %w", e.EntityID(), e.TypeName(), err)
		}
		updates = append(updates, data)
	}
	return updates, nil
}
