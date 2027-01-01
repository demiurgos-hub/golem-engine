package registry

import (
	"encoding/binary"
	"sync"
	"sync/atomic"

	"github.com/demiurgos-hub/golem-engine/golem/pb"
	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

// DirtyReporter is optionally implemented by entities that tell the registry
// when they have changes to flush. FlushAll calls FlushUpdate on every other
// published entity each tick; an entity that reports is visited only at the
// flush after its publication, at the flush after a DirtyHandle.Mark, and then
// at every flush until FlushUpdate returns nil. Replication output is the same
// either way.
//
// BindDirtyHandle is called with the registry locked whenever the entity is
// published (inserted, committed from provisional setup or installed by
// ReplaceWithoutHooks) and must not call back into the registry. Returning
// false declines: the entity is polled as if it did not implement the
// interface. An entity that returns true must call h.Mark whenever it gains a
// change that FlushUpdate would return, at the latest before the mutation is
// visible to another goroutine's FlushUpdate, and must stop using an earlier
// handle. A missed Mark leaves the change unsent until the next one.
//
// Generated Synced* types implement it and accept the handle, also when a
// wrapper type that embeds one is registered. A wrapper that overrides
// FlushUpdate to return or prepare changes the generated setters do not report
// must override BindDirtyHandle to return false, or mark them itself.
type DirtyReporter interface {
	BindDirtyHandle(h *DirtyHandle) bool
}

// DirtyHandle is how one published DirtyReporter tells its registry that it
// has changes to flush. The registry creates one per publication and stops
// listening to it when the entity is deleted or replaced.
type DirtyHandle struct {
	inQueue         atomic.Bool
	retired         atomic.Bool
	reset           bool
	deferred        bool // set and consumed only by the direct flush goroutine
	isDirect        bool
	isDirectCompact bool
	isOwnerScoped   bool
	interestSlot    uint32
	id              int64
	q               *dirtyQueue
	direct          DirectFlushEntity
	directCompact   DirectCompactFlushEntity
	entity          Entity
	ownerScoped     OwnerScopedEntity
}

const unboundInterestSlot = ^uint32(0)

// SlotDeltaHot holds one frame descriptor. A zero value means no delta.
// The caller clears the table between ticks.
type SlotDeltaHot struct {
	AuthOff      uint32
	AuthLenFlags uint32 // low 28 bits: AuthLen; bit 30: hasOwnerDiff; bit 31: hasPub
}

// SlotDeltaOwner holds the cold owner-redaction fields touched only when
// SlotDeltaHasOwnerDiff is set on the corresponding SlotDeltaHot entry.
type SlotDeltaOwner struct {
	ID     int64
	PubOff uint32
	PubLen uint32
}

// SlotCompactHot holds one compact datagram frame descriptor plus entity ID
// and dirty mask in a 32-byte cache-line-aligned slot. Gen == tickGen marks
// slots flushed on the current tick, avoiding per-tick table clears.
type SlotCompactHot struct {
	Gen          uint32
	AuthOff      uint32
	AuthLenFlags uint32 // low 28 bits: framed len (4+compactLen); bit 29: fallback; bit 30: hasOwnerDiff; bit 31: hasPub
	_            uint32
	ID           int64
	Mask         uint64
}

// SlotCompactOwner holds the cold public-view compact frame descriptor touched
// only when SlotCompactHasOwnerDiff is set on the corresponding SlotCompactHot.
type SlotCompactOwner struct {
	PubMask uint64
	PubOff  uint32
	PubLen  uint32
}

// FlushedCompactMeta holds compact delta metadata for unbound or polled
// entities not written directly into SlotCompactHot during FlushAllCompactInto.
type FlushedCompactMeta struct {
	ID           int64
	Mask         uint64
	PubMask      uint64
	InterestSlot uint32
	AuthOff      uint32
	AuthLen      uint32
	PubOff       uint32
	PubLen       uint32
	Fallback     bool
	HasOwnerDiff bool
	HasPub       bool
}

const (
	// SlotDeltaLenMask masks the frame byte length stored in SlotDelta.AuthLenFlags.
	SlotDeltaLenMask uint32 = (1 << 28) - 1
	// SlotCompactFallback marks compact deltas that must resolve via fallback
	// (oversized, non-direct, or custom entities).
	SlotCompactFallback uint32 = 1 << 29
	// SlotDeltaHasOwnerDiff marks deltas whose non-owner view differs from authoritative.
	SlotDeltaHasOwnerDiff uint32 = 1 << 30
	// SlotDeltaHasPub marks a separate public frame on an owner-specific delta.
	SlotDeltaHasPub uint32 = 1 << 31
	// SlotCompactHasOwnerDiff aliases SlotDeltaHasOwnerDiff for compact slots.
	SlotCompactHasOwnerDiff uint32 = SlotDeltaHasOwnerDiff
	// SlotCompactHasPub aliases SlotDeltaHasPub for compact slots.
	SlotCompactHasPub uint32 = SlotDeltaHasPub
)

// PackSlotDeltaFlags packs authLen and visibility flags into SlotDelta.AuthLenFlags.
func PackSlotDeltaFlags(authLen uint32, hasOwnerDiff, hasPub bool) uint32 {
	v := authLen & SlotDeltaLenMask
	if hasOwnerDiff {
		v |= SlotDeltaHasOwnerDiff
	}
	if hasPub && (hasOwnerDiff || authLen == 0) {
		v |= SlotDeltaHasPub
	}
	return v
}

// PackSlotCompactFlags packs framed compact byte length and fallback/visibility flags.
func PackSlotCompactFlags(authLen uint32, fallback, hasOwnerDiff, hasPub bool) uint32 {
	v := authLen & SlotDeltaLenMask
	if fallback {
		v |= SlotCompactFallback
	}
	if hasOwnerDiff {
		v |= SlotCompactHasOwnerDiff
	}
	if hasPub && (hasOwnerDiff || authLen == 0) {
		v |= SlotCompactHasPub
	}
	return v
}

// Entity returns the entity as it was registered, which is the wrapper when a
// wrapper type embeds the reporting entity.
func (h *DirtyHandle) Entity() Entity { return h.entity }

// MovementReset flags an ordered reset from the active direct encoder.
func (h *DirtyHandle) MovementReset() { h.reset = true }

func (r *FlushResult) recordReset(e Entity, id int64) bool {
	if m, ok := e.(MovementPublication); ok {
		if _, _, snap := m.Golem_MovementPublication(); snap {
			r.MovementResets = append(r.MovementResets, id)
			return true
		}
	}
	return false
}

// A promoted FlushUpdate drains the embedded entity's dirty fields but cannot
// call the wrapper's FullUpdate. Resolve that view once for all stream peers.
func (r *FlushResult) flushStream(e Entity, id int64) ([]byte, error) {
	data, err := e.FlushUpdate()
	if err != nil || data == nil || !r.recordReset(e, id) {
		return data, err
	}
	if a, ok := e.(DirectFlushEntity); ok && a.Golem_DirectFlushSelf() == any(e) {
		return data, nil
	}
	return ReplicationFull(e, false)
}

func (r *FlushResult) directReset(h *DirtyHandle) {
	if h.reset {
		r.MovementResets = append(r.MovementResets, h.id)
		h.reset = false
	}
}

// Equal dirty masks alone say nothing about unchanged or sync-once private
// fields. Only trust an encoder that compared the complete reset views.
func (h *DirtyHandle) sharedResetView(mask uint64) bool {
	m, ok := h.direct.(interface{ Golem_SharedResetView(uint64) bool })
	return ok && m.Golem_SharedResetView(mask)
}

// DeferFlush keeps a direct reporter queued when all changes were deferred.
// Only the registry-supplied handle for this flush may be passed here.
func (h *DirtyHandle) DeferFlush() { h.deferred = true }

func (h *DirtyHandle) requeueDeferred(queue []*DirtyHandle) []*DirtyHandle {
	if h.deferred {
		h.deferred = false
		return append(queue, h)
	}
	return queue
}

// ClearQueued clears the handle's queued flag. DirectFlushEntity
// implementations call this while holding their entity mutex when a flush sees
// zero dirty bits so concurrent Marks are never missed while dirty entities
// stay queued without atomic stores.
func (h *DirtyHandle) ClearQueued() {
	if h.inQueue.Load() {
		h.inQueue.Store(false)
	}
}

// SetInterestSlot binds the server's dense replication slot to this publication.
func (r *Registry) SetInterestSlot(entityID int64, slot uint32) {
	r.mu.Lock()
	if h := r.reporters[entityID]; h != nil {
		h.interestSlot = slot
	}
	r.mu.Unlock()
}

// Mark queues the entity for the next FlushAll. It is safe to call from any
// goroutine, including while holding the entity's own lock and from inside
// FlushUpdate. Repeated calls while already queued return lock-free via one
// atomic load; only the first Mark for a batch acquires the queue mutex.
func (h *DirtyHandle) Mark() {
	if h.inQueue.Load() || h.retired.Load() {
		return
	}
	q := h.q
	q.mu.Lock()
	if !h.retired.Load() && !h.inQueue.Load() {
		h.inQueue.Store(true)
		q.pending = append(q.pending, h)
	}
	q.mu.Unlock()
}

// dirtyQueue holds the handles to visit at the next flush. A flush takes the
// whole batch in one critical section and clears each handle's inQueue flag
// right before calling FlushUpdate, so a Mark that arrives concurrently after
// the entity's flush lands in the next batch instead of being lost.
type dirtyQueue struct {
	mu      sync.Mutex
	pending []*DirtyHandle
	spare   []*DirtyHandle // the previous batch's storage, reused
	requeue []*DirtyHandle // handles to re-enqueue at the end of a flush
}

// take returns the pending handles. The caller returns the batch with release.
func (q *dirtyQueue) take() []*DirtyHandle {
	q.mu.Lock()
	batch := q.pending
	q.pending, q.spare = q.spare[:0], nil
	q.mu.Unlock()
	return batch
}

// release hands a taken batch back so its storage is reused, without keeping
// its entities alive.
func (q *dirtyQueue) release(batch []*DirtyHandle) {
	clear(batch)
	q.mu.Lock()
	q.spare = batch[:0]
	q.mu.Unlock()
}

// enqueueMany appends handles not yet retired or queued under one mutex lock.
func (q *dirtyQueue) enqueueMany(handles []*DirtyHandle) {
	if len(handles) == 0 {
		return
	}
	q.mu.Lock()
	for _, h := range handles {
		if !h.retired.Load() && !h.inQueue.Load() {
			h.inQueue.Store(true)
			q.pending = append(q.pending, h)
		}
	}
	q.mu.Unlock()
}

// enqueueStillQueued appends handles whose inQueue flag stayed true (never
// cleared while flushing) directly back into q.pending under one mutex lock
// with zero per-handle atomic stores.
func (q *dirtyQueue) enqueueStillQueued(handles []*DirtyHandle) {
	if len(handles) == 0 {
		return
	}
	q.mu.Lock()
	for _, h := range handles {
		if !h.retired.Load() {
			q.pending = append(q.pending, h)
		}
	}
	q.mu.Unlock()
}

// retire makes h ignore further Marks.
func (q *dirtyQueue) retire(h *DirtyHandle) {
	q.mu.Lock()
	h.retired.Store(true)
	q.mu.Unlock()
}

// trackPublishedLocked indexes a newly published entity: in the dense published
// slice, as a Ticker, and as either a reporting entity or one FlushAll polls.
// Every publication path calls it after storing the entity in r.entities.
// Caller holds r.mu.
func (r *Registry) trackPublishedLocked(id int64, e Entity) {
	ver := r.structVer.Add(1)
	r.recordStructEventLocked(ver, StructEvent{Kind: StructAdded, ID: id, Entity: e})
	if r.publishedIdx == nil {
		r.publishedIdx = make(map[int64]int)
	}
	r.publishedIdx[id] = len(r.published)
	r.published = append(r.published, e)

	r.trackTickerLocked(id, e)
	if reporter, ok := e.(DirtyReporter); ok {
		h := &DirtyHandle{q: &r.dirty, entity: e, id: id, interestSlot: unboundInterestSlot}
		if df, ok := e.(DirectFlushEntity); ok && any(e) == df.Golem_DirectFlushSelf() {
			h.direct = df
			h.isDirect = true
		}
		if dc, ok := e.(DirectCompactFlushEntity); ok && any(e) == dc.Golem_DirectFlushSelf() {
			h.directCompact = dc
			h.isDirectCompact = true
		}
		if os, ok := e.(OwnerScopedEntity); ok {
			h.ownerScoped = os
			h.isOwnerScoped = true
		}
		if reporter.BindDirtyHandle(h) {
			if !h.isDirect {
				r.nonDirectCount.Add(1)
			}
			if r.polled == nil {
				// The first reporting entity: until now FlushAll polled
				// r.entities itself.
				r.polled = make(map[int64]Entity, len(r.entities))
				for pid, pe := range r.entities {
					if _, reports := r.reporters[pid]; !reports {
						r.polled[pid] = pe
					}
				}
			}
			delete(r.polled, id)
			if r.reporters == nil {
				r.reporters = make(map[int64]*DirtyHandle)
			}
			r.reporters[id] = h
			// A spawn is sent as a full state without FlushUpdate, so the
			// entity may hold changes from before or during its first tick:
			// the flush after the spawn polls it.
			h.Mark()
			return
		}
	}
	r.nonDirectCount.Add(1)
	if r.polled != nil {
		r.polled[id] = e
	}
}

// untrackPublishedLocked drops the indexes of a published entity that is
// being removed. Caller holds r.mu.
func (r *Registry) untrackPublishedLocked(id int64) {
	ver := r.structVer.Add(1)
	r.recordStructEventLocked(ver, StructEvent{Kind: StructRemoved, ID: id})
	if idx, ok := r.publishedIdx[id]; ok {
		last := len(r.published) - 1
		if idx != last {
			moved := r.published[last]
			r.published[idx] = moved
			r.publishedIdx[moved.EntityID()] = idx
		}
		r.published[last] = nil
		r.published = r.published[:last]
		delete(r.publishedIdx, id)
	}
	delete(r.tickers, id)
	delete(r.polled, id)
	if h := r.reporters[id]; h != nil {
		if !h.isDirect {
			r.nonDirectCount.Add(-1)
		}
		r.dirty.retire(h)
		delete(r.reporters, id)
	} else {
		r.nonDirectCount.Add(-1)
	}
}

// resetPublishedIndexesLocked drops every index of published entities, for
// ReplaceWithoutHooks, which then tracks the new entities. Caller holds r.mu.
func (r *Registry) resetPublishedIndexesLocked() {
	ver := r.structVer.Add(1)
	r.resetStructLogLocked(ver)
	r.nonDirectCount.Store(0)
	clear(r.published)
	r.published = r.published[:0]
	clear(r.publishedIdx)
	r.tickers = nil
	r.polled = nil
	for _, h := range r.reporters {
		r.dirty.retire(h)
	}
	r.reporters = nil
}

// flushReportersLocked calls FlushUpdate on the reporting entities queued
// since the previous flush and appends their deltas to result. An entity that
// returned a delta is queued again, so the next flush polls it once more
// (resetting its flush mask) even if nothing marks it. Caller holds r.mu.
func (r *Registry) flushReportersLocked(result *FlushResult, spawnedIDs map[int64]bool) error {
	batch := r.dirty.take()
	defer r.dirty.release(batch)
	requeue := r.dirty.requeue[:0]
	defer func() {
		clear(requeue)
		r.dirty.requeue = requeue[:0]
	}()
	for i, h := range batch {
		if h.retired.Load() {
			continue // deleted or replaced after it was queued
		}
		if spawnedIDs != nil && spawnedIDs[h.id] {
			h.inQueue.Store(false)
			requeue = append(requeue, h)
			continue
		}
		h.inQueue.Store(false)
		data, err := result.flushStream(h.entity, h.id)
		if err != nil {
			requeue = append(requeue, h)
			for _, rest := range batch[i+1:] {
				if !rest.retired.Load() {
					rest.inQueue.Store(false)
					requeue = append(requeue, rest)
				}
			}
			r.dirty.enqueueMany(requeue)
			return flushError(h.id, h.entity, err)
		}
		if data != nil {
			result.DeltaIDs = append(result.DeltaIDs, h.id)
			result.Deltas = append(result.Deltas, data)
			requeue = append(requeue, h)
		}
	}
	r.dirty.enqueueMany(requeue)
	return nil
}

// flushReportersWrappedLocked is flushReportersLocked encoding deltas directly
// into slab with an optional protobuf ServerMessage wrapper (wrapField > 0).
// When slotHot != nil and an entity's interestSlot is in bounds, its delta
// descriptor is written directly into slotHot[slot] (and slotOwner[slot] only
// when hasOwnerDiff is true), avoiding metaOut append and secondary indexing.
// Unbound or non-slot targets fall back to metaOut. Caller holds r.mu.
func (r *Registry) flushReportersWrappedLocked(
	result *FlushResult,
	spawnedIDs map[int64]bool,
	slab []byte,
	wrapField int,
	populateDeltas bool,
	slotHot []SlotDeltaHot,
	slotOwner []SlotDeltaOwner,
	metaOut []FlushedDeltaMeta,
) ([]byte, []FlushedDeltaMeta, int, error) {
	batch := r.dirty.take()
	defer r.dirty.release(batch)
	requeue := r.dirty.requeue[:0]
	var clearedRequeue []*DirtyHandle
	defer func() {
		clear(requeue)
		r.dirty.requeue = requeue[:0]
	}()
	flushedCount := 0
	slotLen := len(slotHot)
	for i, h := range batch {
		if h.retired.Load() {
			continue
		}
		if spawnedIDs != nil && spawnedIDs[h.id] {
			requeue = append(requeue, h)
			continue
		}
		var (
			rawStart     int
			rawLen       int
			authOff      uint32
			authLen      uint32
			pubOff       uint32
			pubLen       uint32
			hasOwnerDiff bool
			hasPub       bool
			ownerScoped  = h.isOwnerScoped
			err          error
		)
		if h.isDirect {
			// Leave h.inQueue == true while flushing: if dirty, we re-queue h
			// directly without any atomic store; if clean, Golem_AppendFlushUpdate
			// clears h.inQueue under the entity lock so no concurrent Mark is lost.
			if wrapField > 0 {
				start := len(slab)
				slab = append(slab, byte(wrapField<<3|2), 0)
				entStart := len(slab)
				var mask uint64
				slab, mask, err = h.direct.Golem_AppendFlushUpdate(slab, h)
				if err != nil {
					slab = slab[:start]
					goto flushErr
				}
				payloadLen := len(slab) - entStart
				if payloadLen == 0 {
					requeue = h.requeueDeferred(requeue)
					slab = slab[:start]
					continue
				}
				if payloadLen < 0x80 && wrapField < 16 {
					slab[start+1] = byte(payloadLen)
				} else {
					slab = pb.PatchFramedHeader(slab, start, wrapField)
				}
				authOff = uint32(start)
				authLen = uint32(len(slab) - start)
				rawStart = len(slab) - payloadLen
				rawLen = payloadLen
				if ownerScoped {
					pubMask := h.ownerScoped.PublicReplicationMask(mask)
					if pubMask == mask && (!h.reset || h.sharedResetView(mask)) {
						pubOff, pubLen, hasPub = authOff, authLen, true
					} else {
						hasOwnerDiff = true
						if pubMask != 0 {
							pStart := len(slab)
							slab = append(slab, byte(wrapField<<3|2), 0)
							pEntStart := len(slab)
							slab, err = appendPublicDelta(h, slab, pubMask)
							if err != nil {
								slab = slab[:pStart]
								goto flushErr
							}
							if pLen := len(slab) - pEntStart; pLen > 0 {
								if pLen < 0x80 && wrapField < 16 {
									slab[pStart+1] = byte(pLen)
								} else {
									slab = pb.PatchFramedHeader(slab, pStart, wrapField)
								}
								pubOff = uint32(pStart)
								pubLen = uint32(len(slab) - pStart)
								hasPub = true
							} else {
								slab = slab[:pStart]
							}
						}
					}
				} else {
					pubOff, pubLen, hasPub = authOff, authLen, true
				}
			} else {
				entStart := len(slab)
				var mask uint64
				slab, mask, err = h.direct.Golem_AppendFlushUpdate(slab, h)
				if err != nil {
					slab = slab[:entStart]
					goto flushErr
				}
				payloadLen := len(slab) - entStart
				if payloadLen == 0 {
					requeue = h.requeueDeferred(requeue)
					continue
				}
				authOff = uint32(entStart)
				authLen = uint32(payloadLen)
				rawStart = entStart
				rawLen = payloadLen
				if ownerScoped {
					pubMask := h.ownerScoped.PublicReplicationMask(mask)
					if pubMask == mask && (!h.reset || h.sharedResetView(mask)) {
						pubOff, pubLen, hasPub = authOff, authLen, true
					} else {
						hasOwnerDiff = true
						if pubMask != 0 {
							pStart := len(slab)
							slab, err = appendPublicDelta(h, slab, pubMask)
							if err != nil {
								slab = slab[:pStart]
								goto flushErr
							}
							if len(slab) > pStart {
								pubOff = uint32(pStart)
								pubLen = uint32(len(slab) - pStart)
								hasPub = true
							}
						}
					}
				} else {
					pubOff, pubLen, hasPub = authOff, authLen, true
				}
			}
		} else {
			h.inQueue.Store(false)
			var rawDelta []byte
			rawDelta, err = result.flushStream(h.entity, h.id)
			if err != nil {
				clearedRequeue = append(clearedRequeue, h)
				goto flushErr
			}
			if rawDelta == nil {
				continue
			}
			slab, authOff, authLen, pubOff, pubLen, hasOwnerDiff, hasPub, err = r.preparePolledDeltaLocked(h.id, h.entity, rawDelta, slab, wrapField)
			if err != nil {
				clearedRequeue = append(clearedRequeue, h)
				goto flushErr
			}
			if populateDeltas {
				result.DeltaIDs = append(result.DeltaIDs, h.id)
				result.Deltas = append(result.Deltas, rawDelta)
			}
			flushedCount++
			if slot := h.interestSlot; uint(slot) < uint(slotLen) {
				slotHot[slot] = SlotDeltaHot{
					AuthOff:      authOff,
					AuthLenFlags: PackSlotDeltaFlags(authLen, hasOwnerDiff, hasPub),
				}
				if hasOwnerDiff {
					slotOwner[slot] = SlotDeltaOwner{
						ID:     h.id,
						PubOff: pubOff,
						PubLen: pubLen,
					}
				}
			} else {
				metaOut = append(metaOut, FlushedDeltaMeta{
					ID:           h.id,
					InterestSlot: h.interestSlot,
					AuthOff:      authOff,
					AuthLen:      authLen,
					PubOff:       pubOff,
					PubLen:       pubLen,
					HasOwnerDiff: hasOwnerDiff,
					OwnerScoped:  ownerScoped,
					HasPub:       hasPub,
				})
			}
			clearedRequeue = append(clearedRequeue, h)
			continue
		}

		result.directReset(h)
		if populateDeltas {
			result.DeltaIDs = append(result.DeltaIDs, h.id)
			end := rawStart + rawLen
			result.Deltas = append(result.Deltas, slab[rawStart:end:end])
		}
		flushedCount++
		if slot := h.interestSlot; uint(slot) < uint(slotLen) {
			slotHot[slot] = SlotDeltaHot{
				AuthOff:      authOff,
				AuthLenFlags: PackSlotDeltaFlags(authLen, hasOwnerDiff, hasPub),
			}
			if hasOwnerDiff {
				slotOwner[slot] = SlotDeltaOwner{
					ID:     h.id,
					PubOff: pubOff,
					PubLen: pubLen,
				}
			}
		} else {
			metaOut = append(metaOut, FlushedDeltaMeta{
				ID:           h.id,
				InterestSlot: h.interestSlot,
				AuthOff:      authOff,
				AuthLen:      authLen,
				PubOff:       pubOff,
				PubLen:       pubLen,
				HasOwnerDiff: hasOwnerDiff,
				OwnerScoped:  ownerScoped,
				HasPub:       hasPub,
			})
		}
		requeue = append(requeue, h)
		continue

	flushErr:
		if h.isDirect {
			requeue = append(requeue, h)
		}
		for _, rest := range batch[i+1:] {
			if !rest.retired.Load() {
				requeue = append(requeue, rest)
			}
		}
		r.dirty.enqueueStillQueued(requeue)
		r.dirty.enqueueMany(clearedRequeue)
		return slab, metaOut, flushedCount, flushError(h.id, h.entity, err)
	}
	r.dirty.enqueueStillQueued(requeue)
	r.dirty.enqueueMany(clearedRequeue)
	return slab, metaOut, flushedCount, nil
}

// preparePolledDeltaLocked wraps rawDelta into slab and computes public view
// offsets when e is an OwnerScopedEntity. Caller holds r.mu.
func (r *Registry) preparePolledDeltaLocked(
	id int64,
	e Entity,
	rawDelta []byte,
	slab []byte,
	wrapField int,
) (newSlab []byte, authOff, authLen, pubOff, pubLen uint32, hasOwnerDiff, hasPub bool, err error) {
	start := len(slab)
	if wrapField > 0 {
		slab = pb.AppendFramedMessage(slab, wrapField, rawDelta)
	} else {
		slab = append(slab, rawDelta...)
	}
	authOff = uint32(start)
	authLen = uint32(len(slab) - start)

	scoped, isScoped := e.(OwnerScopedEntity)
	if !isScoped {
		return slab, authOff, authLen, authOff, authLen, false, true, nil
	}
	deltaEnt, hasDelta := e.(ReplicationDeltaEntity)
	if m, ok := e.(MovementPublication); ok && hasDelta {
		_, _, snap := m.Golem_MovementPublication()
		hasDelta = !snap
	}
	if !hasDelta {
		pubRaw, err := ReplicationFull(e, true)
		if err != nil {
			return slab, 0, 0, 0, 0, false, false, err
		}
		pStart := len(slab)
		if wrapField > 0 {
			slab = pb.AppendFramedMessage(slab, wrapField, pubRaw)
		} else {
			slab = append(slab, pubRaw...)
		}
		return slab, authOff, authLen, uint32(pStart), uint32(len(slab) - pStart), true, true, nil
	}
	lastMask := deltaEnt.LastFlushMask()
	pubMask := scoped.PublicReplicationMask(lastMask)
	if pubMask == lastMask {
		return slab, authOff, authLen, authOff, authLen, false, true, nil
	}
	if pubMask == 0 {
		return slab, authOff, authLen, 0, 0, true, false, nil
	}
	pubRaw, err := MovementDelta(e, deltaEnt, pubMask)
	if err != nil {
		return slab, 0, 0, 0, 0, false, false, err
	}
	if pubRaw == nil {
		return slab, authOff, authLen, 0, 0, true, false, nil
	}
	pStart := len(slab)
	if wrapField > 0 {
		slab = pb.AppendFramedMessage(slab, wrapField, pubRaw)
	} else {
		slab = append(slab, pubRaw...)
	}
	return slab, authOff, authLen, uint32(pStart), uint32(len(slab) - pStart), true, true, nil
}

// flushReportersCompactLocked flushes dirty reporting entities directly into
// slab as 4-byte length-prefixed compact datagram records and stamps bound
// slots in slotHot with tickGen. Caller holds r.mu.
func (r *Registry) flushReportersCompactLocked(
	result *FlushResult,
	spawnedIDs map[int64]bool,
	slab []byte,
	maxPayloadBytes int,
	populateDeltaIDs bool,
	tickGen uint32,
	slotHot []SlotCompactHot,
	slotOwner []SlotCompactOwner,
	metaOut []FlushedCompactMeta, batchTick uint64,
) ([]byte, []FlushedCompactMeta, int, error) {
	batch := r.dirty.take()
	defer r.dirty.release(batch)
	requeue := r.dirty.requeue[:0]
	var clearedRequeue []*DirtyHandle
	defer func() {
		clear(requeue)
		r.dirty.requeue = requeue[:0]
	}()
	flushedCount := 0
	slotLen := len(slotHot)
	for i, h := range batch {
		if h.retired.Load() {
			continue
		}
		if spawnedIDs != nil && spawnedIDs[h.id] {
			requeue = append(requeue, h)
			continue
		}
		var err error
		if h.isDirectCompact {
			start := len(slab)
			slab = append(slab, 0, 0, 0, 0)
			recStart := len(slab)
			var mask, sample uint64
			var flusher movementFlusher
			if batchTick != 0 {
				flusher, _ = h.directCompact.(movementFlusher)
			}
			if flusher != nil {
				slab, mask, sample, err = flusher.Golem_AppendMovementFlush(slab, h)
			} else {
				slab, mask, err = h.directCompact.Golem_AppendCompactFlushUpdate(slab, h)
			}
			if err != nil {
				slab = slab[:start]
				goto flushErr
			}
			if mask == 0 {
				requeue = h.requeueDeferred(requeue)
				slab = slab[:start]
				continue
			}
			result.directReset(h)
			compactLen := len(slab) - recStart
			framedLen := 4 + compactLen
			var (
				authOff      uint32
				authLen      uint32
				pubOff       uint32
				pubLen       uint32
				pubMask      uint64
				hasOwnerDiff bool
				hasPub       bool
				fallback     bool
			)
			if compactLen == 0 {
				// A forced reliable full state supersedes every outstanding mask.
				slab, mask, fallback = slab[:start], 0, true
			} else if framedLen <= maxPayloadBytes {
				binary.BigEndian.PutUint32(slab[start:recStart], uint32(compactLen))
				if flusher != nil {
					netwire.SetMovementAge(slab[start:recStart], netwire.MovementAge(batchTick, sample))
				} else if batchTick != 0 {
					stampCompact(h.entity, batchTick, mask, slab[start:])
				}
				authOff = uint32(start)
				authLen = uint32(framedLen)
				if h.isOwnerScoped {
					pubMask = h.ownerScoped.PublicReplicationMask(mask)
					if pubMask == mask {
						hasPub = true
					} else {
						hasOwnerDiff = true
						if pubMask != 0 {
							pStart := len(slab)
							slab = append(slab, 0, 0, 0, 0)
							pRecStart := len(slab)
							var sample uint64
							var handled bool
							slab, pubMask, sample, handled, err = EncodeMovement(h.entity, slab, pubMask, true)
							if !handled {
								slab, err = h.directCompact.Golem_AppendCompactDeltaMask(slab, pubMask)
							}
							if err != nil {
								slab = slab[:pStart]
								goto flushErr
							}
							pCompactLen := len(slab) - pRecStart
							pFramedLen := 4 + pCompactLen
							if pCompactLen > 0 && pFramedLen <= maxPayloadBytes {
								binary.BigEndian.PutUint32(slab[pStart:pRecStart], uint32(pCompactLen))
								if batchTick != 0 && handled {
									netwire.SetMovementAge(slab[pStart:pRecStart], netwire.MovementAge(batchTick, sample))
								} else if batchTick != 0 {
									stampCompact(h.entity, batchTick, pubMask, slab[pStart:])
								}
								pubOff = uint32(pStart)
								pubLen = uint32(pFramedLen)
								hasPub = true
							} else {
								slab = slab[:pStart]
								fallback = true
							}
						}
					}
				} else {
					hasPub = true
				}
			} else {
				slab = slab[:start]
				fallback = true
			}
			if populateDeltaIDs {
				result.DeltaIDs = append(result.DeltaIDs, h.id)
			}
			flushedCount++
			if slot := h.interestSlot; uint(slot) < uint(slotLen) {
				slotHot[slot] = SlotCompactHot{
					Gen:          tickGen,
					AuthOff:      authOff,
					AuthLenFlags: PackSlotCompactFlags(authLen, fallback, hasOwnerDiff, hasPub),
					ID:           h.id,
					Mask:         mask,
				}
				if hasOwnerDiff {
					slotOwner[slot] = SlotCompactOwner{
						PubMask: pubMask,
						PubOff:  pubOff,
						PubLen:  pubLen,
					}
				}
			} else {
				metaOut = append(metaOut, FlushedCompactMeta{
					ID:           h.id,
					Mask:         mask,
					PubMask:      pubMask,
					InterestSlot: h.interestSlot,
					AuthOff:      authOff,
					AuthLen:      authLen,
					PubOff:       pubOff,
					PubLen:       pubLen,
					Fallback:     fallback,
					HasOwnerDiff: hasOwnerDiff,
					HasPub:       hasPub,
				})
			}
			requeue = append(requeue, h)
			continue
		}

		{
			h.inQueue.Store(false)
			var rawDelta []byte
			rawDelta, err = h.entity.FlushUpdate()
			if err != nil {
				clearedRequeue = append(clearedRequeue, h)
				goto flushErr
			}
			if rawDelta == nil {
				continue
			}
			result.recordReset(h.entity, h.id)
			mask := compactFallbackMask(h.entity)
			if populateDeltaIDs {
				result.DeltaIDs = append(result.DeltaIDs, h.id)
			}
			flushedCount++
			if slot := h.interestSlot; uint(slot) < uint(slotLen) {
				slotHot[slot] = SlotCompactHot{
					Gen:          tickGen,
					AuthLenFlags: PackSlotCompactFlags(0, true, false, false),
					ID:           h.id,
					Mask:         mask,
				}
			} else {
				metaOut = append(metaOut, FlushedCompactMeta{
					ID:           h.id,
					Mask:         mask,
					InterestSlot: h.interestSlot,
					Fallback:     true,
				})
			}
			clearedRequeue = append(clearedRequeue, h)
			continue
		}

	flushErr:
		if h.isDirectCompact {
			requeue = append(requeue, h)
		}
		for _, rest := range batch[i+1:] {
			if !rest.retired.Load() {
				requeue = append(requeue, rest)
			}
		}
		r.dirty.enqueueStillQueued(requeue)
		r.dirty.enqueueMany(clearedRequeue)
		return slab, metaOut, flushedCount, flushError(h.id, h.entity, err)
	}
	r.dirty.enqueueStillQueued(requeue)
	r.dirty.enqueueMany(clearedRequeue)
	return slab, metaOut, flushedCount, nil
}
