package registry

import (
	"math"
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
//
// Fields are ordered so all hot UpdateGrid and FlushAll fields stay within
// cache line 0 (bytes 0..63).
type DirtyHandle struct {
	inQueue       atomic.Bool       // 0
	retired       atomic.Bool       // 1
	posForce      atomic.Bool       // 2: fallback when 0-arg MarkPos is used
	isDirect      bool              // 3
	isOwnerScoped bool              // 4
	isGlobal      bool              // 5
	_             [2]byte           // 6..7
	interestSlot  uint32            // 8..11: bound by interest.Manager; unboundInterestSlot when unbound
	gridSlot      uint32            // 12..15: bound space-0 Grid slot; unboundInterestSlot when unbound/global
	posXY         atomic.Uint64     // 16..23: packed float32 (x, y) written by MarkPosXY
	lastGridPosXY uint64            // 24..31: last posXY synced into interest.Grid (tick goroutine only)
	id            int64             // 32..39
	q             *dirtyQueue       // 40..47
	direct        DirectFlushEntity // 48..63
	// Cache line 1 (cold on steady-state fast path):
	entity      Entity
	ownerScoped OwnerScopedEntity
}

const unboundInterestSlot = ^uint32(0)

// UnboundSlot is the sentinel value indicating an unbound interest or grid slot.
const UnboundSlot = unboundInterestSlot

func packPosXY(x, y float32) uint64 {
	return uint64(math.Float32bits(x)) | (uint64(math.Float32bits(y)) << 32)
}

// PendingDirtyEntity is one pending dirty entity snapshotted from the dirty
// queue for incremental interest grid updates.
type PendingDirtyEntity struct {
	Entity       Entity
	ID           int64
	InterestSlot uint32
}

// MovedPos is one entity whose 2D horizontal coordinates changed since the
// previous UpdateGrid call, carrying bound interest and grid slots so
// UpdateGrid avoids Entity interface dispatch and secondary slot lookups.
type MovedPos struct {
	InterestSlot uint32
	GridSlot     uint32
	X, Y         float32
}

// SlotDeltaHot packs one entity's tick generation and authoritative slab frame
// descriptor into 12 bytes so stayed-entity delivery performs a single cache
// access per slot on the common non-owner-diff path.
type SlotDeltaHot struct {
	Gen          uint32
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
	// SlotDeltaHasPub marks deltas that have a non-empty non-owner public frame.
	SlotDeltaHasPub uint32 = 1 << 31
)

// PackSlotDeltaFlags packs authLen and visibility flags into SlotDelta.AuthLenFlags.
func PackSlotDeltaFlags(authLen uint32, hasOwnerDiff, hasPub bool) uint32 {
	v := authLen & SlotDeltaLenMask
	if hasOwnerDiff {
		v |= SlotDeltaHasOwnerDiff
	}
	if hasPub {
		v |= SlotDeltaHasPub
	}
	return v
}

// Entity returns the entity as it was registered, which is the wrapper when a
// wrapper type embeds the reporting entity.
func (h *DirtyHandle) Entity() Entity { return h.entity }

// MarkPosXY records the entity's latest 2D interest-plane coordinates and
// queues it for the next flush and incremental interest grid update.
func (h *DirtyHandle) MarkPosXY(x, y float32) {
	h.posXY.Store(packPosXY(x, y))
	h.Mark()
}

// MarkPos records that the entity's position changed and queues it for the
// next flush and incremental interest grid update.
func (h *DirtyHandle) MarkPos() {
	if !h.posForce.Load() {
		h.posForce.Store(true)
	}
	h.Mark()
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

// SetInterestSlot binds the interest manager's dense slot onto the handle of
// entityID so replication and incremental grid updates avoid ID map lookups.
func (r *Registry) SetInterestSlot(entityID int64, slot uint32) {
	r.mu.RLock()
	if h := r.reporters[entityID]; h != nil {
		h.interestSlot = slot
		if slot == unboundInterestSlot {
			h.gridSlot = unboundInterestSlot
		}
	}
	r.mu.RUnlock()
}

// SetInterestSlots binds both the interest manager's dense entity slot and
// space-0 grid slot onto entityID's handle and synchronizes its baseline grid
// coordinates. Pass UnboundSlot for gridSlot when the entity is global or
// outside space 0.
func (r *Registry) SetInterestSlots(entityID int64, interestSlot, gridSlot uint32, x, y float32) {
	r.mu.RLock()
	if h := r.reporters[entityID]; h != nil {
		h.interestSlot = interestSlot
		h.gridSlot = gridSlot
		h.lastGridPosXY = packPosXY(x, y)
	}
	r.mu.RUnlock()
}

// ClearInterestSlot clears the bound interest and grid slots for entityID.
func (r *Registry) ClearInterestSlot(entityID int64) {
	r.SetInterestSlot(entityID, unboundInterestSlot)
}

// AppendMovedPos snapshots non-retired, non-global dirty handles whose
// position changed since the previous UpdateGrid call without per-handle
// atomic stores. Entities with bound grid slots are appended to dst (16 bytes
// each, pointer-free); unbound or 0-arg MarkPos handles go to fallback.
func (r *Registry) AppendMovedPos(dst []MovedPos, fallback []PendingDirtyEntity) ([]MovedPos, []PendingDirtyEntity) {
	q := &r.dirty
	q.mu.Lock()
	for _, h := range q.pending {
		if h.retired.Load() || h.isGlobal {
			continue
		}
		if h.posForce.Load() {
			h.posForce.Store(false)
			fallback = append(fallback, PendingDirtyEntity{
				Entity:       h.entity,
				ID:           h.id,
				InterestSlot: h.interestSlot,
			})
			continue
		}
		raw := h.posXY.Load()
		if raw == h.lastGridPosXY {
			continue
		}
		h.lastGridPosXY = raw
		if h.gridSlot == unboundInterestSlot || h.interestSlot == unboundInterestSlot {
			fallback = append(fallback, PendingDirtyEntity{
				Entity:       h.entity,
				ID:           h.id,
				InterestSlot: h.interestSlot,
			})
			continue
		}
		dst = append(dst, MovedPos{
			InterestSlot: h.interestSlot,
			GridSlot:     h.gridSlot,
			X:            math.Float32frombits(uint32(raw)),
			Y:            math.Float32frombits(uint32(raw >> 32)),
		})
	}
	q.mu.Unlock()
	return dst, fallback
}

// AppendPendingDirty appends all non-retired handles currently queued in the
// dirty queue whose position changed since the previous call to dst so
// interest.Manager.UpdateGrid updates only entities that actually moved.
func (r *Registry) AppendPendingDirty(dst []PendingDirtyEntity) []PendingDirtyEntity {
	q := &r.dirty
	q.mu.Lock()
	for _, h := range q.pending {
		if h.retired.Load() {
			continue
		}
		forced := h.posForce.Load()
		if forced {
			h.posForce.Store(false)
		}
		raw := h.posXY.Load()
		if forced || raw != h.lastGridPosXY {
			h.lastGridPosXY = raw
			dst = append(dst, PendingDirtyEntity{
				Entity:       h.entity,
				ID:           h.id,
				InterestSlot: h.interestSlot,
			})
		}
	}
	q.mu.Unlock()
	return dst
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
		var px, py float32
		if sp, ok3D := e.(Spatial3DEntity); ok3D {
			px, _, py = sp.Position3D()
		} else {
			px, py = e.Position()
		}
		packedPos := packPosXY(px, py)
		h := &DirtyHandle{
			q:             &r.dirty,
			entity:        e,
			id:            id,
			interestSlot:  unboundInterestSlot,
			gridSlot:      unboundInterestSlot,
			isGlobal:      e.IsGlobal(),
			lastGridPosXY: packedPos,
		}
		h.posXY.Store(packedPos)
		if df, ok := e.(DirectFlushEntity); ok && any(e) == df.Golem_DirectFlushSelf() {
			h.direct = df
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
	tickGen uint32,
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
				slab, mask, err = h.direct.Golem_AppendFlushUpdate(slab)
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
				var mask uint64
				slab, mask, err = h.direct.Golem_AppendFlushUpdate(slab)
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
			if slot := h.interestSlot; int(slot) < slotLen {
				slotHot[slot] = SlotDeltaHot{
					Gen:          tickGen,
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
			result.Deltas = append(result.Deltas, slab[rawStart:rawStart+rawLen])
		}
		flushedCount++
		if slot := h.interestSlot; int(slot) < slotLen {
			slotHot[slot] = SlotDeltaHot{
				Gen:          tickGen,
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
