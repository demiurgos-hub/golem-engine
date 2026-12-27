package golem

import (
	"fmt"
	"slices"
	"sync"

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
	v := r.sample.ReplicaView
	v.State = slices.Clone(v.State)
	return v, true
}

type sample struct {
	ReplicaView
	owner int64

	group                    string
	global                   bool
	full, delta, publicDelta []byte
	base                     uint64
	physical                 *physicalCopy
	cell                     *authorityCell
	authority                *authority // cell's value for Generation
}

// A replica is a read-only registry projection, with no simulation interfaces.
// The backend's predicted pose never overwrites the accepted network sample.
type replica struct {
	sample             *sample
	dirty, incremental bool
	local              localBody
	cell               *authorityCell // sample.cell
	seen               *authority     // last directory value that kept this copy
}

func (r *replica) EntityID() int64  { return r.sample.ID }
func (r *replica) TypeName() string { return r.sample.Type }
func (r *replica) Position() (float32, float32) {
	return float32(r.sample.Position.X), float32(r.sample.Position.Y)
}
func (r *replica) IsGlobal() bool                        { return r.sample.global }
func (r *replica) FixedGlobal()                          {}
func (r *replica) StateRevision() uint64                 { return r.sample.Revision }
func (r *replica) FullUpdate() ([]byte, error)           { return r.sample.full, nil }
func (r *replica) PublicFullUpdate() ([]byte, error)     { return r.sample.State, nil }
func (r *replica) PublicReplicationMask(m uint64) uint64 { return m }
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
func (r *replica) PublicFlushUpdate() []byte {
	if r.incremental {
		return r.sample.publicDelta
	}
	return r.sample.State
}

// A publication exists while an entity is within reach of another Worker, or
// until every former subscriber was told that it left.
type publication struct {
	last  *sample
	cell  *authorityCell
	owned *authority // cell's value while this Worker owns the entity
	peers map[WorkerID]bool
	tick  uint64 // last publish pass that found the entity within reach
	owner uint64 // registry.OwnerVersion that last.owner was read at
	retry bool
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

// ownerOf returns prev's owner without a lookup while no owner changed.
func (pub *publication) ownerOf(reg *registry.Registry, id int64, prev *sample) int64 {
	version := reg.OwnerVersion()
	if prev != nil && pub.owner == version {
		return prev.owner
	}
	owner, _ := reg.Owner(id)
	pub.owner = version
	return owner
}

// sampleChunk bounds how much one long-lived sample can keep alive.
const sampleChunk = 4096

// retain appends one immutable encoding to storage shared by this Worker's
// samples. A full chunk is abandoned to the samples that still refer to it.
func (w *Worker) retain(encode func([]byte) []byte) []byte {
	if cap(w.samples)-len(w.samples) < 256 {
		w.samples = make([]byte, 0, sampleChunk)
	}
	start := len(w.samples)
	b := encode(w.samples)
	if cap(b) == cap(w.samples) {
		w.samples = b
	}
	return b[start:len(b):len(b)]
}

func (w *Worker) encodeDelta(e Entity, d registry.ReplicationDeltaEntity, mask uint64) ([]byte, error) {
	if a, ok := e.(registry.DirectFlushEntity); ok && a.Golem_DirectFlushSelf() == any(e) {
		var err error
		data := w.retain(func(b []byte) []byte {
			b, err = a.Golem_AppendDeltaMask(b, mask)
			return b
		})
		return data, err
	}
	data, err := d.MarshalDeltaMask(mask)
	return slices.Clone(data), err
}

func (w *Worker) capture(e Entity, pub *publication, prev *sample) (*sample, error) {
	id := e.EntityID()
	gen := pub.owned.generation
	s := &sample{cell: pub.cell, authority: pub.owned, ReplicaView: ReplicaView{ID: id, Type: e.TypeName(), Position: entityPoint(e), Generation: gen, Sequence: w.tick, Authority: w.id}, global: e.IsGlobal()}
	if spatial, ok := e.(registry.Spatial3DEntity); ok {
		_, y, _ := spatial.Position3D()
		s.Elevation = float64(y)
	}
	if r, ok := e.(registry.StateRevisioner); ok {
		s.Revision = r.StateRevision()
	}
	w.interestMu.Lock()
	s.group = w.visibility.EntityGroup(id)
	s.owner = pub.ownerOf(w.reg, id, prev)
	w.interestMu.Unlock()
	scoped, private := e.(registry.OwnerScopedEntity)
	d, tracked := e.(registry.ReplicationDeltaEntity)
	// Each message includes a shared immutable recovery baseline. A slow peer
	// that missed any intermediate mask can immediately resume from it.
	var mask, public uint64
	if tracked && prev != nil && prev.owner == s.owner && prev.Generation == gen && prev.Sequence+1 == s.Sequence {
		if mask = d.LastFlushMask(); mask != 0 {
			s.base = prev.Revision
			public = mask
			if private {
				public = scoped.PublicReplicationMask(mask)
			}
		}
	}
	var err error
	// Generated entities append to shared storage. Wrappers that override an
	// encoder keep using their own methods.
	if a, ok := e.(fullAppender); ok && a.Golem_DirectFlushSelf() == any(e) {
		s.full = w.retain(func(b []byte) []byte { return a.Golem_AppendFullUpdate(b, bool(authoritativeView)) })
		s.State = s.full
		if private {
			s.State = w.retain(func(b []byte) []byte { return a.Golem_AppendFullUpdate(b, bool(publicView)) })
		}
	} else {
		data, err := e.FullUpdate()
		if err != nil {
			return nil, err
		}
		s.full = slices.Clone(data)
		s.State = s.full
		if private {
			if data, err = scoped.PublicFullUpdate(); err != nil {
				return nil, err
			}
			s.State = slices.Clone(data)
		}
	}
	if mask != 0 {
		if s.delta, err = w.encodeDelta(e, d, mask); err != nil {
			return nil, err
		}
		if public == mask {
			s.publicDelta = s.delta
		} else if public != 0 {
			if s.publicDelta, err = w.encodeDelta(e, d, public); err != nil {
				return nil, err
			}
		}
	}
	s.physical, err = w.capturePhysical(e)
	return s, err
}

// publish offers changed entities to the Workers that can see them and starts
// handoffs of entities beyond the border. The interest pass has just indexed
// every position, so entities deep inside the region need no visit of their own.
func (w *Worker) publish() error {
	nearby := false
	if w.onUpdates == nil && !w.hasReplicationObservers() {
		w.scratch, nearby = w.interest.AppendWithinReach(w.scratch[:0], w.reg, &w.reach)
	}
	if !nearby {
		// Something may have moved or been created since the interest pass.
		w.scratch = w.reg.AppendAll(w.scratch[:0])
	}
	defer func() { clear(w.scratch) }()
	for _, e := range w.scratch {
		if _, remote := e.(*replica); remote {
			continue
		}
		if err := w.publishEntity(e); err != nil {
			return err
		}
	}
	for id, pub := range w.published {
		if pub.tick == w.tick {
			continue
		}
		e, ok := w.reg.Get(id)
		if !ok {
			delete(w.published, id)
			continue
		}
		if err := w.publishEntity(e); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) publishEntity(e Entity) error {
	q := entityPoint(e)
	global := e.IsGlobal()
	id := e.EntityID()
	pub := w.published[id]
	if !global && !w.reach.Within(q.X, q.Y) {
		if pub == nil {
			return nil
		}
		if len(pub.peers) == 0 {
			delete(w.published, id)
			return nil
		}
	}
	dst, inside := w.partition.Locate(q)
	if inside && dst != w.id && w.outgoing[id] == nil {
		w.offerMove(id, dst, nil, nil)
	}
	if pub == nil {
		cell := w.gateway.authorityCell(id)
		if cell == nil {
			return nil // Deleted within this pass. Its cell told the peers.
		}
		pub = &publication{cell: cell, owned: cell.Load(), peers: make(map[WorkerID]bool, 1)}
		w.published[id] = pub
	}
	pub.tick = w.tick
	old := pub.last
	if old != nil && !pub.retry && old.physical == nil && w.physics == nil &&
		w.space0.collision == nil && w.space0.collision3D == nil && old.Position == q && old.global == global {
		if v, ok := e.(registry.StateRevisioner); ok && old.Revision == v.StateRevision() {
			w.interestMu.Lock()
			group := w.visibility.EntityGroup(id)
			owner := pub.ownerOf(w.reg, id, old)
			w.interestMu.Unlock()
			if old.owner == owner && old.group == group {
				return nil
			}
		}
	}
	pub.retry = false
	// The value cannot change here. A handoff builds a new publication and a
	// deletion drops this one.
	var snapshot *sample
	gen := pub.owned.generation
	for _, peer := range w.gateway.workers {
		if peer == w {
			continue
		}
		visible := global || w.partition.sees(peer.id, q)
		if !visible && !pub.peers[peer.id] {
			continue
		}
		u := update{id: id, generation: gen, seq: w.tick}
		if visible {
			if snapshot == nil {
				var err error
				snapshot, err = w.capture(e, pub, old)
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
	pub.last = snapshot
	return nil
}

func (w *Worker) forget(id int64) {
	w.gateway.release(id)
	delete(w.published, id)
	delete(w.paths, id)
	if h := w.outgoing[id]; h != nil {
		h.complete(ErrAuthority)
		delete(w.outgoing, id)
	}
}

// Check the authority directory even on idle ticks. Deletion never relies
// on space in the coalescing update queue.
func (w *Worker) receiveReplicas() error {
	batch := w.inbox.drain()
	defer w.inbox.recycle(batch)
	for id, u := range batch {
		r := w.replicas[id]
		if u.value != nil {
			// The publisher's authority is still the current one. Any transfer,
			// deletion or reuse of the ID stores or leaves another value.
			if u.value.cell.Load() != u.value.authority {
				continue
			}
		} else {
			if r == nil {
				continue
			}
			a := r.cell.Load()
			if a.worker == nil || a.worker == w || a.generation != u.generation {
				continue
			}
		}
		if r != nil && r.sample.Generation == u.generation && r.sample.Sequence >= u.seq {
			continue
		}
		if u.value == nil {
			if err := w.dropReplica(id, true); err != nil {
				return err
			}
		} else if err := w.acceptSample(u.value); err != nil {
			return err
		}
	}
	if w.physics != nil && len(batch) > 0 {
		if err := w.physics.world.Synchronize(); err != nil {
			return err
		}
	}
	for id, r := range w.replicas {
		a := r.cell.Load()
		if a == r.seen {
			continue // Accepting a newer sample cannot invalidate this decision.
		}
		// A transfer can overtake a pending exit from the previous authority.
		if a.worker == nil || a.lifetime > r.sample.Generation ||
			a.generation > r.sample.Generation && !r.sample.global && !w.partition.sees(w.id, a.landing) {
			if err := w.dropReplica(id, true); err != nil {
				return err
			}
			continue
		}
		r.seen = a
	}
	return nil
}

func (s *sample) supersededBy(next *sample) bool {
	return s.Generation < next.Generation || s.Generation == next.Generation && s.Sequence < next.Sequence
}

func (w *Worker) acceptSample(s *sample) error {
	id := s.ID
	r := w.replicas[id]
	if r != nil && r.sample.global != s.global && r.sample.supersededBy(s) {
		// Publish again, so the registry sees a fixed kind per publication.
		if err := w.dropReplica(id, false); err != nil {
			return err
		}
		r = nil
	}
	fresh := r == nil
	var owner int64
	if fresh {
		r = &replica{sample: s, cell: s.cell}
		if err := w.reg.AddWithoutSpawn(r); err != nil {
			return err
		}
		w.replicas[id] = r
	} else {
		prev := r.sample
		if !prev.supersededBy(s) {
			return nil
		}
		r.incremental = prev.Generation == s.Generation && prev.Revision == s.base && s.delta != nil && !r.dirty
		r.dirty = r.dirty || prev.Revision != s.Revision || prev.owner != s.owner || prev.Generation != s.Generation || !slices.Equal(s.full, prev.full)
		r.sample, r.cell = s, s.cell
		owner = prev.owner
	}
	w.interestMu.Lock()
	if fresh || owner != s.owner {
		w.reg.SetOwner(id, s.owner)
	}
	if fresh || w.visibility.EntityGroup(id) != s.group {
		w.visibility.SetEntityGroup(id, s.group)
	}
	w.interestMu.Unlock()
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
