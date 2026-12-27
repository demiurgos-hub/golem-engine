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
}

// A replica is a read-only registry projection, with no simulation interfaces.
// The backend's predicted pose never overwrites the accepted network sample.
type replica struct {
	sample             *sample
	dirty, incremental bool
	local              localBody
	seen               *authority // last directory value that kept this copy
}

func (r *replica) EntityID() int64  { return r.sample.ID }
func (r *replica) TypeName() string { return r.sample.Type }
func (r *replica) Position() (float32, float32) {
	return float32(r.sample.Position.X), float32(r.sample.Position.Y)
}
func (r *replica) IsGlobal() bool                        { return r.sample.global }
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

// A publication exists while an entity is within reach of another Worker, or
// until every former subscriber was told that it left.
type publication struct {
	last  *sample
	cell  *authorityCell
	peers map[WorkerID]bool
	tick  uint64 // last publish pass that found the entity within reach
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

func (w *Worker) capture(e Entity, cell *authorityCell, gen uint64, prev *sample) (*sample, error) {
	id := e.EntityID()
	s := &sample{cell: cell, ReplicaView: ReplicaView{ID: id, Type: e.TypeName(), Position: entityPoint(e), Generation: gen, Sequence: w.tick, Authority: w.id}, global: e.IsGlobal()}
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
	data, err := e.FullUpdate()
	if err != nil {
		return nil, err
	}
	s.full = slices.Clone(data)
	s.State = s.full
	scoped, private := e.(registry.OwnerScopedEntity)
	if private {
		data, err = scoped.PublicFullUpdate()
		if err != nil {
			return nil, err
		}
		s.State = slices.Clone(data)
	}
	// Each message includes a shared immutable recovery baseline. A slow peer
	// that missed any intermediate mask can immediately resume from it.
	if d, ok := e.(registry.ReplicationDeltaEntity); ok && prev != nil && prev.owner == s.owner && prev.Generation == gen && prev.Sequence+1 == s.Sequence {
		if mask := d.LastFlushMask(); mask != 0 {
			s.base = prev.Revision
			data, err = d.MarshalDeltaMask(mask)
			if err != nil {
				return nil, err
			}
			s.delta = slices.Clone(data)
			s.publicDelta = s.delta
			if private {
				data, err = d.MarshalDeltaMask(scoped.PublicReplicationMask(mask))
				if err != nil {
					return nil, err
				}
				s.publicDelta = slices.Clone(data)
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
		pub = &publication{cell: cell, peers: make(map[WorkerID]bool, 1)}
		w.published[id] = pub
	}
	pub.tick = w.tick
	old := pub.last
	if old != nil && !pub.retry && old.physical == nil && w.physics == nil &&
		w.space0.collision == nil && w.space0.collision3D == nil && old.Position == q && old.global == global {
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
	pub.retry = false
	var snapshot *sample
	var gen uint64
	if a := pub.cell.Load(); a.worker == w {
		gen = a.generation
	}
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
				snapshot, err = w.capture(e, pub.cell, gen, old)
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
		var cell *authorityCell
		if u.value != nil {
			cell = u.value.cell
		} else if r != nil {
			cell = r.sample.cell
		} else {
			continue
		}
		a := cell.Load()
		if a.worker == nil || a.worker == w || a.generation != u.generation {
			continue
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
		a := r.sample.cell.Load()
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

func (w *Worker) acceptSample(s *sample) error {
	id := s.ID
	r := w.replicas[id]
	fresh := r == nil
	var owner int64
	if fresh {
		r = &replica{sample: s}
		if err := w.reg.AddWithoutSpawn(r); err != nil {
			return err
		}
		w.replicas[id] = r
	} else {
		prev := r.sample
		if prev.Generation > s.Generation || prev.Generation == s.Generation && prev.Sequence >= s.Sequence {
			return nil
		}
		r.incremental = prev.Generation == s.Generation && prev.Revision == s.base && s.delta != nil && !r.dirty
		r.dirty = r.dirty || prev.Revision != s.Revision || prev.owner != s.owner || prev.Generation != s.Generation || !slices.Equal(s.full, prev.full)
		r.sample = s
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
