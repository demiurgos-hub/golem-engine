package registry

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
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
	position    atomic.Uint64
	spatial     bool
	appendDelta func([]byte) ([]byte, bool)
	q           *dirtyQueue
	entity      Entity
	id          int64
	// stamp is q.gen+1 while the handle is in q.pending. The slot is
	// guarded by q.mu. Retirement clears it before the next flush.
	row   int // index in Registry.reporting while published
	slot  int
	stamp atomic.Uint64
	// retired turns true when the registry drops the entity. Guarded by q.mu.
	retired bool
}

// Entity returns the entity as it was registered, which is the wrapper when a
// wrapper type embeds the reporting entity.
func (h *DirtyHandle) Entity() Entity { return h.entity }

// SetDeltaAppender registers the generated encoder during BindDirtyHandle.
// It must flush exactly like FlushUpdate, appending one update (nothing when
// clean). True certifies that every field in that update is public.
// Encoders on distinct entities may run concurrently under the registry
// lock and must not invoke application callbacks or access the registry.
func (h *DirtyHandle) SetDeltaAppender(fn func([]byte) ([]byte, bool)) { h.appendDelta = fn }

// BindInterestPosition opts a non-global entity into projected position
// snapshots during BindDirtyHandle. Use X/Y for 2D and X/Z for 3D.
// Publish every change before releasing the entity lock, including restores.
func (h *DirtyHandle) BindInterestPosition(x, y float32) {
	h.spatial = true
	h.UpdateInterestPosition(x, y)
}

// UpdateInterestPosition publishes both coordinates atomically. It is a
// no-op on nil and non-spatial handles, including generated wrappers.
func (h *DirtyHandle) UpdateInterestPosition(x, y float32) {
	if h != nil && h.spatial {
		h.position.Store(uint64(math.Float32bits(x)) | uint64(math.Float32bits(y))<<32)
	}
}

// InterestPoint is one entity's projection onto the interest plane.
type InterestPoint struct {
	ID   int64
	X, Y float32
}

// AppendInterestPositions appends a single-space snapshot when every
// published entity reports positions. Otherwise it returns dst and false.
func (r *Registry) AppendInterestPositions(dst []InterestPoint) ([]InterestPoint, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.reporting) != len(r.entities) || len(r.spaces) != 0 {
		return dst, false
	}
	start := len(dst)
	for _, h := range r.reporting {
		if !h.spatial {
			return dst[:start], false
		}
		p := h.position.Load()
		dst = append(dst, InterestPoint{h.id, math.Float32frombits(uint32(p)), math.Float32frombits(uint32(p >> 32))})
	}
	return dst, true
}

// Mark queues the entity for the next FlushAll. It is safe to call from any
// goroutine, including while holding the entity's own lock and from inside
// FlushUpdate, and costs one short lock; repeated calls between two flushes
// queue the entity once.
func (h *DirtyHandle) Mark() {
	q := h.q
	if h.stamp.Load() == q.gen.Load()+1 {
		return
	}
	q.mu.Lock()
	if stamp := q.gen.Load() + 1; !h.retired && h.stamp.Load() != stamp {
		h.stamp.Store(stamp)
		h.slot = len(q.pending)
		q.pending = append(q.pending, dirtyWork{h, h.id, h.appendDelta})
	}
	q.mu.Unlock()
}

// Keep the hot fields contiguous. An idle or deleted handle need not be
// dereferenced while flushing thousands of moving entities.
type dirtyWork struct {
	h           *DirtyHandle
	id          int64
	appendDelta func([]byte) ([]byte, bool)
}

// dirtyQueue holds the handles to visit at the next flush. A flush takes the
// whole batch and starts a new generation in one critical section, so a Mark
// that arrives while the batch is being flushed is queued for the next flush
// instead of being lost.
type dirtyQueue struct {
	mu      sync.Mutex
	gen     atomic.Uint64
	pending []dirtyWork
	spare   []dirtyWork // the previous batch's storage, reused
}

// take returns the pending handles and starts a new generation. The caller
// returns the batch with release.
func (q *dirtyQueue) take() []dirtyWork {
	q.mu.Lock()
	batch := q.pending
	q.pending, q.spare = q.spare[:0], nil
	q.gen.Add(1)
	q.mu.Unlock()
	return batch
}

// release hands a taken batch back so its storage is reused, without keeping
// its entities alive.
func (q *dirtyQueue) release(batch []dirtyWork) {
	clear(batch)
	q.mu.Lock()
	q.spare = batch[:0]
	q.mu.Unlock()
}

// rearm carries changed handles into the next generation in one locked
// pass. Setters may have already queued some of them during serialization.
func (q *dirtyQueue) rearm(changed []dirtyWork) {
	q.mu.Lock()
	stamp := q.gen.Load() + 1
	for _, work := range changed {
		h := work.h
		if h.stamp.Load() != stamp {
			h.stamp.Store(stamp)
			h.slot = len(q.pending)
			q.pending = append(q.pending, work)
		}
	}
	q.mu.Unlock()
}

// retire makes h ignore further Marks.
func (q *dirtyQueue) retire(h *DirtyHandle) {
	q.mu.Lock()
	h.retired = true
	if h.stamp.Load() == q.gen.Load()+1 {
		q.pending[h.slot] = dirtyWork{}
	}
	q.mu.Unlock()
}

// trackPublishedLocked indexes a newly published entity: as a Ticker, and as
// either a reporting entity or one FlushAll polls. Every publication path
// calls it after storing the entity in r.entities. Caller holds r.mu.
func (r *Registry) trackPublishedLocked(id int64, e Entity) {
	r.trackTickerLocked(id, e)
	if reporter, ok := e.(DirtyReporter); ok {
		h := &DirtyHandle{q: &r.dirty, entity: e, id: id}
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
			h.row = len(r.reporting)
			r.reporting = append(r.reporting, h)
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
	delete(r.tickers, id)
	delete(r.polled, id)
	if h := r.reporters[id]; h != nil {
		last := len(r.reporting) - 1
		end := r.reporting[last]
		end.row = h.row
		r.reporting[h.row] = end
		r.reporting[last] = nil
		r.reporting = r.reporting[:last]
		r.dirty.retire(h)
		delete(r.reporters, id)
	}
}

// resetPublishedIndexesLocked drops every index of published entities, for
// ReplaceWithoutHooks, which then tracks the new entities. Caller holds r.mu.
func (r *Registry) resetPublishedIndexesLocked() {
	r.tickers = nil
	r.polled = nil
	for _, h := range r.reporters {
		r.dirty.retire(h)
	}
	r.reporting = nil
	r.reporters = nil
}

// flushReportersLocked calls FlushUpdate on the reporting entities queued
// since the previous flush and appends their deltas to result. An entity that
// returned a delta is queued again, so the next flush polls it once more
// (resetting its flush mask) even if nothing marks it. Caller holds r.mu.
func (r *Registry) flushReportersLocked(result *FlushResult, spawnedIDs map[int64]bool, buf *FlushBuffer) error {
	batch := r.dirty.take()
	defer r.dirty.release(batch)
	if buf != nil && len(batch) >= 1024 && runtime.GOMAXPROCS(0) > 1 && allEncoded(batch) {
		buf.encodeBatch(result, batch, spawnedIDs, &r.dirty)
		return nil
	}
	changed := batch[:0]
	defer func() { r.dirty.rearm(changed) }()
	for i, work := range batch {
		if work.h == nil {
			continue // deleted or replaced after it was queued
		}
		if spawnedIDs != nil && spawnedIDs[work.id] {
			changed = append(changed, work)
			continue
		}
		var data []byte
		var err error
		public := false
		if buf != nil && work.appendDelta != nil {
			start := len(buf.data)
			buf.data, public = work.appendDelta(buf.data)
			if len(buf.data) > start {
				data = buf.data[start:len(buf.data):len(buf.data)]
			}
		} else {
			data, err = work.h.entity.FlushUpdate()
		}
		if err != nil {
			// Keep this entity and the ones not visited yet for the next flush.
			for _, rest := range batch[i:] {
				if rest.h != nil {
					rest.h.Mark()
				}
			}
			return flushError(work.id, work.h.entity, err)
		}
		if data != nil {
			result.DeltaIDs = append(result.DeltaIDs, work.id)
			result.Deltas = append(result.Deltas, data)
			if buf != nil {
				buf.Public = append(buf.Public, public)
			}
			changed = append(changed, work)
		}
	}
	return nil
}

// A stripe owns the output of one consecutive run of generated encoders.
// Preserve queue order when assembling the result and rearming handles.
type encodingStripe struct {
	data    []byte
	ids     []int64
	public  []bool
	deltas  [][]byte
	changed []dirtyWork
}

func allEncoded(batch []dirtyWork) bool {
	for i := range batch {
		if batch[i].h != nil && batch[i].appendDelta == nil {
			return false
		}
	}
	return true
}

func (buf *FlushBuffer) encodeBatch(result *FlushResult, batch []dirtyWork, spawned map[int64]bool, q *dirtyQueue) {
	var wg sync.WaitGroup
	count := min(len(buf.stripes), runtime.GOMAXPROCS(0), len(batch)/512)
	for i := 1; i < count; i++ {
		part := batch[i*len(batch)/count : (i+1)*len(batch)/count]
		wg.Go(func() { buf.stripes[i].encodeRange(part, spawned) })
	}
	buf.stripes[0].encodeRange(batch[:len(batch)/count], spawned)
	wg.Wait()
	for i := range count {
		stripe := &buf.stripes[i]
		result.DeltaIDs = append(result.DeltaIDs, stripe.ids...)
		result.Deltas = append(result.Deltas, stripe.deltas...)
		buf.Public = append(buf.Public, stripe.public...)
		q.rearm(stripe.changed)
		stripe.changed = nil
	}
}

func (s *encodingStripe) encodeRange(batch []dirtyWork, spawned map[int64]bool) {
	clear(s.deltas)
	data, ids, deltas, public := s.data[:0], s.ids[:0], s.deltas[:0], s.public[:0]
	changed := batch[:0]
	for _, work := range batch {
		if work.h == nil {
			continue
		}
		if spawned != nil && spawned[work.id] {
			changed = append(changed, work)
			continue
		}
		start := len(data)
		var shared bool
		data, shared = work.appendDelta(data)
		if len(data) == start {
			continue
		}
		ids = append(ids, work.id)
		deltas = append(deltas, data[start:len(data):len(data)])
		public = append(public, shared)
		changed = append(changed, work)
	}
	s.data, s.ids, s.deltas, s.public, s.changed = data, ids, deltas, public, changed
}
