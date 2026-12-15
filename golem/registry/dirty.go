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
	q           *dirtyQueue
	entity      Entity
	direct      DirectFlushEntity
	ownerScoped OwnerScopedEntity
	id          int64
	// inQueue is true while the handle is queued in q.pending. Cleared by the
	// flush goroutine immediately before calling FlushUpdate so concurrent
	// Marks after a flush always observe false, while repeated Marks of an
	// already-queued entity return without locking q.mu.
	inQueue atomic.Bool
	// retired turns true when the registry drops the entity (under r.mu and q.mu).
	retired atomic.Bool
}

// Entity returns the entity as it was registered, which is the wrapper when a
// wrapper type embeds the reporting entity.
func (h *DirtyHandle) Entity() Entity { return h.entity }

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
	r.structVer.Add(1)
	if r.publishedIdx == nil {
		r.publishedIdx = make(map[int64]int)
	}
	r.publishedIdx[id] = len(r.published)
	r.published = append(r.published, e)

	r.trackTickerLocked(id, e)
	if reporter, ok := e.(DirtyReporter); ok {
		h := &DirtyHandle{q: &r.dirty, entity: e, id: id}
		if df, ok := e.(DirectFlushEntity); ok && any(e) == df.Golem_DirectFlushSelf() {
			h.direct = df
		}
		if os, ok := e.(OwnerScopedEntity); ok {
			h.ownerScoped = os
		}
		if reporter.BindDirtyHandle(h) {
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
	if r.polled != nil {
		r.polled[id] = e
	}
}

// untrackPublishedLocked drops the indexes of a published entity that is
// being removed. Caller holds r.mu.
func (r *Registry) untrackPublishedLocked(id int64) {
	r.structVer.Add(1)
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
		r.dirty.retire(h)
		delete(r.reporters, id)
	}
}

// resetPublishedIndexesLocked drops every index of published entities, for
// ReplaceWithoutHooks, which then tracks the new entities. Caller holds r.mu.
func (r *Registry) resetPublishedIndexesLocked() {
	r.structVer.Add(1)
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
// into slab with an optional protobuf ServerMessage wrapper (wrapField > 0) and
// recording precomputed owner/public metadata in metaOut. Caller holds r.mu.
func (r *Registry) flushReportersWrappedLocked(
	result *FlushResult,
	spawnedIDs map[int64]bool,
	slab []byte,
	wrapField int,
	metaOut []FlushedDeltaMeta,
) ([]byte, []FlushedDeltaMeta, error) {
	batch := r.dirty.take()
	defer r.dirty.release(batch)
	requeue := r.dirty.requeue[:0]
	defer func() {
		clear(requeue)
		r.dirty.requeue = requeue[:0]
	}()
	for i, h := range batch {
		if h.retired.Load() {
			continue
		}
		if spawnedIDs != nil && spawnedIDs[h.id] {
			h.inQueue.Store(false)
			requeue = append(requeue, h)
			continue
		}
		h.inQueue.Store(false)
		var (
			rawDelta     []byte
			wrappedAuth  []byte
			wrappedPub   []byte
			ownerSID     int64
			hasOwnerDiff bool
			ownerScoped  = h.ownerScoped != nil
			err          error
		)
		if h.direct != nil {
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
				slab = pb.PatchFramedHeader(slab, start, wrapField)
				wrappedAuth = slab[start:]
				rawDelta = slab[len(slab)-payloadLen:]
				if h.ownerScoped != nil {
					pubMask := h.ownerScoped.PublicReplicationMask(mask)
					if pubMask == mask {
						wrappedPub = wrappedAuth
					} else {
						hasOwnerDiff = true
						ownerSID = r.owners[h.id]
						if pubMask != 0 {
							pStart := len(slab)
							slab = append(slab, byte(wrapField<<3|2), 0)
							pEntStart := len(slab)
							slab, err = h.direct.Golem_AppendDeltaMask(slab, pubMask)
							if err != nil {
								slab = slab[:pStart]
								goto flushErr
							}
							if len(slab) > pEntStart {
								slab = pb.PatchFramedHeader(slab, pStart, wrapField)
								wrappedPub = slab[pStart:]
							} else {
								slab = slab[:pStart]
							}
						}
					}
				} else {
					wrappedPub = wrappedAuth
				}
			} else {
				entStart := len(slab)
				var mask uint64
				slab, mask, err = h.direct.Golem_AppendFlushUpdate(slab)
				if err != nil {
					slab = slab[:entStart]
					goto flushErr
				}
				if len(slab) == entStart {
					continue
				}
				rawDelta = slab[entStart:]
				wrappedAuth = rawDelta
				if h.ownerScoped != nil {
					pubMask := h.ownerScoped.PublicReplicationMask(mask)
					if pubMask == mask {
						wrappedPub = wrappedAuth
					} else {
						hasOwnerDiff = true
						ownerSID = r.owners[h.id]
						if pubMask != 0 {
							pStart := len(slab)
							slab, err = h.direct.Golem_AppendDeltaMask(slab, pubMask)
							if err != nil {
								slab = slab[:pStart]
								goto flushErr
							}
							if len(slab) > pStart {
								wrappedPub = slab[pStart:]
							}
						}
					}
				} else {
					wrappedPub = wrappedAuth
				}
			}
		} else {
			rawDelta, err = h.entity.FlushUpdate()
			if err != nil {
				goto flushErr
			}
			if rawDelta == nil {
				continue
			}
			slab, wrappedAuth, wrappedPub, ownerSID, hasOwnerDiff, err = r.preparePolledDeltaLocked(h.id, h.entity, rawDelta, slab, wrapField)
			if err != nil {
				goto flushErr
			}
		}

		result.DeltaIDs = append(result.DeltaIDs, h.id)
		result.Deltas = append(result.Deltas, rawDelta)
		metaOut = append(metaOut, FlushedDeltaMeta{
			ID:           h.id,
			WrappedAuth:  wrappedAuth,
			WrappedPub:   wrappedPub,
			OwnerSID:     ownerSID,
			HasOwnerDiff: hasOwnerDiff,
			OwnerScoped:  ownerScoped,
		})
		requeue = append(requeue, h)
		continue

	flushErr:
		requeue = append(requeue, h)
		for _, rest := range batch[i+1:] {
			if !rest.retired.Load() {
				rest.inQueue.Store(false)
				requeue = append(requeue, rest)
			}
		}
		r.dirty.enqueueMany(requeue)
		return slab, metaOut, flushError(h.id, h.entity, err)
	}
	r.dirty.enqueueMany(requeue)
	return slab, metaOut, nil
}

// preparePolledDeltaLocked wraps rawDelta into slab and computes public view
// bytes when e is an OwnerScopedEntity. Caller holds r.mu.
func (r *Registry) preparePolledDeltaLocked(
	id int64,
	e Entity,
	rawDelta []byte,
	slab []byte,
	wrapField int,
) (newSlab, wrappedAuth, wrappedPub []byte, ownerSID int64, hasOwnerDiff bool, err error) {
	if wrapField > 0 {
		start := len(slab)
		slab = pb.AppendFramedMessage(slab, wrapField, rawDelta)
		wrappedAuth = slab[start:]
	} else {
		wrappedAuth = rawDelta
	}
	scoped, isScoped := e.(OwnerScopedEntity)
	if !isScoped {
		return slab, wrappedAuth, wrappedAuth, 0, false, nil
	}
	deltaEnt, hasDelta := e.(ReplicationDeltaEntity)
	if !hasDelta {
		// Fall back to PublicFullUpdate for non-delta owner-scoped entities.
		pubRaw, err := scoped.PublicFullUpdate()
		if err != nil {
			return slab, nil, nil, 0, false, err
		}
		if wrapField > 0 {
			pStart := len(slab)
			slab = pb.AppendFramedMessage(slab, wrapField, pubRaw)
			wrappedPub = slab[pStart:]
		} else {
			wrappedPub = pubRaw
		}
		return slab, wrappedAuth, wrappedPub, r.owners[id], true, nil
	}
	lastMask := deltaEnt.LastFlushMask()
	pubMask := scoped.PublicReplicationMask(lastMask)
	if pubMask == lastMask {
		return slab, wrappedAuth, wrappedAuth, 0, false, nil
	}
	ownerSID = r.owners[id]
	if pubMask == 0 {
		return slab, wrappedAuth, nil, ownerSID, true, nil
	}
	pubRaw, err := deltaEnt.MarshalDeltaMask(pubMask)
	if err != nil {
		return slab, nil, nil, 0, false, err
	}
	if pubRaw == nil {
		return slab, wrappedAuth, nil, ownerSID, true, nil
	}
	if wrapField > 0 {
		pStart := len(slab)
		slab = pb.AppendFramedMessage(slab, wrapField, pubRaw)
		wrappedPub = slab[pStart:]
	} else {
		wrappedPub = pubRaw
	}
	return slab, wrappedAuth, wrappedPub, ownerSID, true, nil
}
