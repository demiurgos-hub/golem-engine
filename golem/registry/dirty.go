package registry

import (
	"sync"
	"sync/atomic"

	"github.com/demiurgos-hub/golem-engine/golem/pb"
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
	inQueue       atomic.Bool
	retired       atomic.Bool
	isDirect      bool
	isOwnerScoped bool
	interestSlot  uint32
	id            int64
	q             *dirtyQueue
	direct        DirectFlushEntity
	compact       compactAppender
	entity        Entity
	ownerScoped   OwnerScopedEntity
}

const unboundInterestSlot = ^uint32(0)

type compactAppender interface {
	Golem_AppendCompactFlush([]byte, *DirtyHandle) ([]byte, uint64)
}

// CompactSlot describes a compact record in the flush slab. A zero mask
// indicates that the recipient-aware path must handle this change.
type CompactSlot struct {
	ID       int64
	Mask     uint64
	Off, Len uint32
	Owner    int64
	Scoped   bool
}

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

const (
	// SlotDeltaLenMask masks the frame byte length stored in SlotDelta.AuthLenFlags.
	SlotDeltaLenMask uint32 = (1 << 28) - 1
	// SlotDeltaHasOwnerDiff marks deltas whose non-owner view differs from authoritative.
	SlotDeltaHasOwnerDiff uint32 = 1 << 30
	// SlotDeltaHasPub marks a separate public frame on an owner-specific delta.
	SlotDeltaHasPub uint32 = 1 << 31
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

// Entity returns the entity as it was registered, which is the wrapper when a
// wrapper type embeds the reporting entity.
func (h *DirtyHandle) Entity() Entity { return h.entity }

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
			h.compact, _ = e.(compactAppender)
			h.isDirect = true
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
		data, err := h.entity.FlushUpdate()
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
	compact []CompactSlot,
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
			mask         uint64
			err          error
		)
		if slot := h.interestSlot; uint(slot) < uint(len(compact)) && h.compact != nil {
			start := len(slab)
			slab, mask = h.compact.Golem_AppendCompactFlush(slab, h)
			if mask == 0 {
				continue
			}
			// A recipient-dependent record must be rebuilt from the flushed
			// mask. Never expose its authoritative bytes through the slot.
			if ownerScoped && h.ownerScoped.PublicReplicationMask(mask) != mask {
				slab = slab[:start]
			} else {
				c := CompactSlot{ID: h.id, Mask: mask, Off: uint32(start), Len: uint32(len(slab) - start), Scoped: ownerScoped}
				if ownerScoped {
					c.Owner = r.owners[h.id]
				}
				compact[slot] = c
			}
			result.DeltaIDs = append(result.DeltaIDs, h.id)
			result.Deltas = append(result.Deltas, nil)
			metaOut = append(metaOut, FlushedDeltaMeta{ID: h.id, InterestSlot: slot, OwnerScoped: ownerScoped})
			requeue = append(requeue, h)
			flushedCount++
			continue
		}
		if h.isDirect {
			// Leave h.inQueue == true while flushing: if dirty, we re-queue h
			// directly without any atomic store; if clean, Golem_AppendFlushUpdate
			// clears h.inQueue under the entity lock so no concurrent Mark is lost.
			if wrapField > 0 {
				start := len(slab)
				slab = append(slab, byte(wrapField<<3|2), 0)
				entStart := len(slab)
				slab, mask, err = h.direct.Golem_AppendFlushUpdate(slab, h)
				if err != nil {
					slab = slab[:start]
					goto flushErr
				}
				payloadLen := len(slab) - entStart
				if payloadLen == 0 {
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
					if pubMask == mask {
						pubOff, pubLen, hasPub = authOff, authLen, true
					} else {
						hasOwnerDiff = true
						if pubMask != 0 {
							pStart := len(slab)
							slab = append(slab, byte(wrapField<<3|2), 0)
							pEntStart := len(slab)
							slab, err = h.direct.Golem_AppendDeltaMask(slab, pubMask)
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
				slab, mask, err = h.direct.Golem_AppendFlushUpdate(slab, h)
				if err != nil {
					slab = slab[:entStart]
					goto flushErr
				}
				payloadLen := len(slab) - entStart
				if payloadLen == 0 {
					continue
				}
				authOff = uint32(entStart)
				authLen = uint32(payloadLen)
				rawStart = entStart
				rawLen = payloadLen
				if ownerScoped {
					pubMask := h.ownerScoped.PublicReplicationMask(mask)
					if pubMask == mask {
						pubOff, pubLen, hasPub = authOff, authLen, true
					} else {
						hasOwnerDiff = true
						if pubMask != 0 {
							pStart := len(slab)
							slab, err = h.direct.Golem_AppendDeltaMask(slab, pubMask)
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
			rawDelta, err = h.entity.FlushUpdate()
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
	if !hasDelta {
		pubRaw, err := scoped.PublicFullUpdate()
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
	pubRaw, err := deltaEnt.MarshalDeltaMask(pubMask)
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
