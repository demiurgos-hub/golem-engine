package golem

import (
	"fmt"
	"iter"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// ReplicaView is a detached, public snapshot. State contains an encoded
// EntityUpdate and may be retained by the caller.
type ReplicaView struct {
	ID                             int64
	Type                           string
	Position                       Point
	Elevation                      float64 // Y for 3D entities, zero for 2D
	Revision, Generation, Sequence uint64
	Authority                      WorkerID
	State                          []byte
}

// Replica looks up a visible remote entity on the Worker tick.
func (w *Worker) Replica(id int64) (ReplicaView, bool) {
	r := w.replicas[id]
	if r == nil {
		return ReplicaView{}, false
	}
	return r.view(), true
}

// Replicas iterates over the Worker's remote entities in unspecified order.
// Iterate on the Worker tick. Each public snapshot may be retained by the
// caller, just like the result of Replica.
func (w *Worker) Replicas() iter.Seq[ReplicaView] {
	return func(yield func(ReplicaView) bool) {
		for _, r := range w.replicas {
			if !yield(r.view()) {
				return
			}
		}
	}
}

func (r *replica) view() ReplicaView {
	v := r.sample.ReplicaView
	v.State = slices.Clone(v.State)
	return v
}

type sample struct {
	ReplicaView
	owner int64

	group                    string
	global                   bool
	full, delta, publicDelta []byte
	base                     uint64
	physical                 *physicalCopy
}

// A replica is a read-only registry projection, with no simulation interfaces.
// The backend's predicted pose never overwrites the accepted network sample.
type replica struct {
	sample             *sample
	revoked            *atomic.Bool
	handle             *registry.DirtyHandle
	dirty, incremental bool
	local              localBody
}

func (r *replica) EntityID() int64  { return r.sample.ID }
func (r *replica) TypeName() string { return r.sample.Type }
func (r *replica) Position() (float32, float32) {
	return float32(r.sample.Position.X), float32(r.sample.Position.Y)
}
func (r *replica) IsGlobal() bool                    { return r.sample.global }
func (r *replica) StateRevision() uint64             { return r.sample.Revision }
func (r *replica) FullUpdate() ([]byte, error)       { return r.sample.full, nil }
func (r *replica) PublicFullUpdate() ([]byte, error) { return r.sample.State, nil }

// Replicas have two immutable encodings. The local mask selects a view,
// never a set of fields in a game's schema.
const replicaPublic uint64 = 1
const replicaPrivate uint64 = 2

func (r *replica) PublicReplicationMask(m uint64) uint64 { return m & replicaPublic }
func (r *replica) BindDirtyHandle(h *registry.DirtyHandle) bool {
	r.handle = h
	return true
}
func (r *replica) Golem_DirectFlushSelf() any { return r }
func (r *replica) Golem_AppendFullUpdate(dst []byte, public bool) []byte {
	if public {
		return append(dst, r.sample.State...)
	}
	return append(dst, r.sample.full...)
}

func (r *replica) Golem_AppendFlushUpdate(dst []byte, queued *registry.DirtyHandle) ([]byte, uint64, error) {
	if !r.dirty {
		queued.ClearQueued()
		return dst, 0, nil
	}
	r.dirty = false
	full, public := r.sample.full, r.sample.State
	if r.incremental {
		full, public = r.sample.delta, r.sample.publicDelta
		if len(public) == 0 {
			return append(dst, full...), replicaPrivate, nil
		}
	}
	mask := replicaPublic
	if !slices.Equal(full, public) {
		mask |= replicaPrivate
	}
	return append(dst, full...), mask, nil
}

func (r *replica) Golem_AppendDeltaMask(dst []byte, mask uint64) ([]byte, error) {
	if mask&replicaPublic == 0 {
		return dst, nil
	}
	if r.incremental {
		return append(dst, r.sample.publicDelta...), nil
	}
	return append(dst, r.sample.State...), nil
}

func (r *replica) FlushUpdate() ([]byte, error) {
	if !r.dirty {
		return nil, nil
	}
	r.dirty = false
	if r.incremental {
		return r.sample.delta, nil
	}
	return r.FullUpdate()
}

type publication struct {
	visited    uint64
	generation uint64
	last       *sample
	peers      map[WorkerID]bool
	retry      bool
}
type update struct {
	id              int64
	generation, seq uint64
	value           *sample // nil ends a subscription
}

type replicaTransport interface {
	offer(update) (bool, bool)
	drain() map[int64]update
	recycle(map[int64]update)
}
type replicaQueue struct {
	mu           sync.Mutex
	items, spare map[int64]update
}

func newReplicaQueue() *replicaQueue { return &replicaQueue{items: make(map[int64]update)} }
func (q *replicaQueue) offer(u update) (bool, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	old, found := q.items[u.id]
	if found && (old.generation > u.generation || old.generation == u.generation && old.seq > u.seq) {
		return true, true
	}
	if !found && len(q.items) >= 4096 {
		return false, false
	}
	q.items[u.id] = u
	return true, found
}
func (q *replicaQueue) drain() map[int64]update {
	q.mu.Lock()
	defer q.mu.Unlock()
	items := q.items
	q.items, q.spare = q.spare, nil
	if q.items == nil {
		q.items = make(map[int64]update)
	}
	return items
}
func (q *replicaQueue) recycle(m map[int64]update) {
	clear(m)
	q.mu.Lock()
	q.spare = m
	q.mu.Unlock()
}

// Generated encoders append to unused tails. Once published, those bytes
// must stay immutable even if a neighbour falls behind for many ticks.
func (w *Worker) replicaBuffer() []byte {
	if cap(w.replicaBuf) < 256 {
		w.replicaBuf = make([]byte, 0, 4096)
	}
	return w.replicaBuf
}

func (w *Worker) sealReplica(data []byte) []byte {
	if cap(data) <= 4096 {
		w.replicaBuf = data[len(data):]
	}
	return data[:len(data):len(data)]
}

func (w *Worker) replicaDelta(d registry.ReplicationDeltaEntity, mask uint64) ([]byte, error) {
	if a, ok := d.(registry.DirectFlushEntity); ok && a.Golem_DirectFlushSelf() == any(d) {
		b, err := a.Golem_AppendDeltaMask(w.replicaBuffer(), mask)
		if err != nil {
			return nil, err
		}
		return w.sealReplica(b), nil
	}
	b, err := d.MarshalDeltaMask(mask)
	return slices.Clone(b), err
}

func (w *Worker) capture(e Entity, gen uint64, prev *sample) (*sample, error) {
	id := e.EntityID()
	s := &sample{ReplicaView: ReplicaView{ID: id, Type: e.TypeName(), Position: entityPoint(e), Generation: gen, Sequence: w.tick, Authority: w.id}, global: e.IsGlobal()}
	if spatial, ok := e.(registry.Spatial3DEntity); ok {
		_, y, _ := spatial.Position3D()
		s.Elevation = float64(y)
	}
	if r, ok := e.(registry.StateRevisioner); ok {
		s.Revision = r.StateRevision()
	}
	w.interestMu.Lock()
	s.group = w.visibility.EntityGroup(id)
	s.owner, _ = w.reg.Owner(id)
	w.interestMu.Unlock()
	var err error
	scoped, private := e.(registry.OwnerScopedEntity)
	if a, ok := e.(fullAppender); ok && a.Golem_DirectFlushSelf() == any(e) {
		s.full = w.sealReplica(a.Golem_AppendFullUpdate(w.replicaBuffer(), false))
		s.State = s.full
		if private {
			s.State = w.sealReplica(a.Golem_AppendFullUpdate(w.replicaBuffer(), true))
		}
	} else {
		data, err := e.FullUpdate()
		if err != nil {
			return nil, err
		}
		s.full = slices.Clone(data)
		s.State = s.full
		if private {
			data, err = scoped.PublicFullUpdate()
			if err != nil {
				return nil, err
			}
			s.State = slices.Clone(data)
		}
	}
	// Each message includes a shared immutable recovery baseline. A slow peer
	// that missed any intermediate mask can immediately resume from it.
	if d, ok := e.(registry.ReplicationDeltaEntity); ok && prev != nil && prev.owner == s.owner && prev.Generation == gen && prev.Sequence+1 == s.Sequence {
		if mask := d.LastFlushMask(); mask != 0 {
			s.base = prev.Revision
			if s.delta, err = w.replicaDelta(d, mask); err != nil {
				return nil, err
			}
			s.publicDelta = s.delta
			if private {
				if public := scoped.PublicReplicationMask(mask); public == 0 {
					s.publicDelta = nil
				} else if public != mask {
					if s.publicDelta, err = w.replicaDelta(d, public); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	s.physical, err = w.capturePhysical(e)
	return s, err
}

func (w *Worker) publish() error {
	// Only bare direct reporters have stable positions after the grid pass.
	// Callbacks and structural changes require a fresh registry snapshot.
	indexed := false
	if w.onUpdates == nil && !w.hasReplicationObservers() {
		w.scratch, indexed = w.interest.AppendWithinReach(w.scratch[:0], w.reg, &w.reach)
	}
	if !indexed {
		w.scratch = w.reg.AppendAll(w.scratch[:0])
	}
	defer clear(w.scratch)
	for _, e := range w.scratch {
		if _, remote := e.(*replica); remote {
			continue
		}
		if err := w.publishEntity(e); err != nil {
			return err
		}
	}
	if indexed {
		// A previous peer must receive an exit on a move into the interior.
		for id, pub := range w.published {
			if pub.visited != w.tick {
				if e, ok := w.Get(id); ok {
					if err := w.publishEntity(e); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (w *Worker) publishEntity(e Entity) error {
	id := e.EntityID()
	q := entityPoint(e)
	dst, inside := w.partition.Locate(q)
	if inside && dst != w.id && w.outgoing[id] == nil {
		w.offerMove(id, dst, nil, nil)
	}
	pub := w.published[id]
	var old *sample
	if pub != nil {
		pub.visited = w.tick
		old = pub.last
	}
	if old != nil && !pub.retry && old.physical == nil && w.physics == nil &&
		w.space0.collision == nil && w.space0.collision3D == nil && old.Position == q && old.global == e.IsGlobal() {
		if v, ok := e.(registry.StateRevisioner); ok && old.Revision == v.StateRevision() {
			w.interestMu.Lock()
			group := w.visibility.EntityGroup(id)
			owner, _ := w.reg.Owner(id)
			w.interestMu.Unlock()
			if old.owner == owner && old.group == group {
				return nil
			}
		}
	}
	if pub != nil {
		pub.retry = false
	}
	var snapshot *sample
	for _, peer := range w.gateway.workers {
		if peer == w {
			continue
		}
		visible := e.IsGlobal() || w.partition.sees(peer.id, q)
		if !visible && (pub == nil || !pub.peers[peer.id]) {
			continue
		}
		// Interior entities need neither publication state nor a shared
		// authority lookup. Adoption replaces this generation before reuse.
		if pub == nil {
			pub = &publication{visited: w.tick, generation: w.AuthorityGeneration(id), peers: make(map[WorkerID]bool)}
			w.published[id] = pub
		}
		u := update{id: id, generation: pub.generation, seq: w.tick}
		if visible {
			if snapshot == nil {
				var err error
				snapshot, err = w.capture(e, pub.generation, old)
				if err != nil {
					return fmt.Errorf("publish entity %d: %w", id, err)
				}
			}
			u.value = snapshot
		}
		ok, merged := peer.inbox.offer(u)
		if !ok {
			pub.retry = true
			w.counters.retries.Add(1)
			continue
		}
		if merged {
			w.counters.coalesced.Add(1)
		}
		w.counters.updates.Add(1)
		if visible {
			pub.peers[peer.id] = true
		} else {
			delete(pub.peers, peer.id)
		}
	}
	if pub != nil {
		pub.last = snapshot
		if !pub.retry && len(pub.peers) == 0 {
			delete(w.published, id)
		}
	}
	return nil
}

func (w *Worker) forget(id int64) {
	if a, ok := w.gateway.owners.LoadAndDelete(id); ok {
		a.(authority).revoked.Store(true)
	}
	delete(w.published, id)
	delete(w.paths, id)
	if h := w.outgoing[id]; h != nil {
		h.complete(ErrAuthority)
		delete(w.outgoing, id)
	}
}

// Check revocations even on idle ticks. Deletion never relies on space in
// the coalescing update queue. Only a new generation needs a directory read.
func (w *Worker) receiveReplicas() error {
	batch := w.inbox.drain()
	defer w.inbox.recycle(batch)
	for id, u := range batch {
		r := w.replicas[id]
		var revoked *atomic.Bool
		if r != nil && r.sample.Generation == u.generation {
			revoked = r.revoked
			if r.sample.Sequence >= u.seq || revoked.Load() {
				continue
			}
		} else {
			a := w.gateway.authority(id)
			if a.worker == nil || a.worker == w || a.generation != u.generation {
				continue
			}
			revoked = a.revoked
		}
		if u.value == nil {
			if err := w.dropReplica(id, true); err != nil {
				return err
			}
		} else if err := w.acceptSample(u.value, revoked); err != nil {
			return err
		}
	}
	if w.physics != nil && len(batch) > 0 {
		if err := w.physics.world.Synchronize(); err != nil {
			return err
		}
	}
	for id, r := range w.replicas {
		if !r.revoked.Load() {
			continue
		}
		a := w.gateway.authority(id)
		// A transfer can overtake a pending exit from the previous authority.
		if a.worker == nil || a.lifetime > r.sample.Generation ||
			a.generation > r.sample.Generation && !r.sample.global && !w.partition.sees(w.id, a.landing) {
			if err := w.dropReplica(id, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *Worker) acceptSample(s *sample, revoked *atomic.Bool) error {
	id := s.ID
	r := w.replicas[id]
	if r != nil {
		if r.sample.Generation > s.Generation || r.sample.Generation == s.Generation && r.sample.Sequence >= s.Sequence {
			return nil
		}
		// Direct reporters have a stable global/spatial classification.
		if r.sample.global != s.global {
			if err := w.dropReplica(id, false); err != nil {
				return err
			}
			r = nil
		}
	}
	metadataChanged := r == nil || r.sample.owner != s.owner || r.sample.group != s.group
	if r == nil {
		r = &replica{sample: s}
		if err := w.reg.AddWithoutSpawn(r); err != nil {
			return err
		}
		w.replicas[id] = r
	} else {
		prev := r.sample
		r.incremental = prev.Generation == s.Generation && prev.Revision == s.base && s.delta != nil && !r.dirty
		r.dirty = r.dirty || prev.Revision != s.Revision || prev.owner != s.owner || prev.Generation != s.Generation || !slices.Equal(s.full, prev.full)
		r.sample = s
		if r.dirty {
			r.handle.Mark()
		}
	}
	r.revoked = revoked
	if metadataChanged {
		w.interestMu.Lock()
		w.reg.SetOwner(id, s.owner)
		w.visibility.SetEntityGroup(id, s.group)
		w.interestMu.Unlock()
	}
	return w.correctBody(r)
}

func (w *Worker) dropReplica(id int64, exit bool) error {
	r := w.replicas[id]
	if r == nil {
		return nil
	}
	if err := w.removeCopy(id, r); err != nil {
		return err
	}
	w.reg.Withdraw(id, exit)
	delete(w.replicas, id)
	w.interestMu.Lock()
	w.visibility.RemoveEntity(id)
	w.interestMu.Unlock()
	return nil
}
