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

const (
	replicaMaskSame        uint64 = 1
	replicaMaskPrivateOnly uint64 = 2
	replicaMaskDiff        uint64 = 3
)

type sample struct {
	ReplicaView
	owner int64

	group                             string
	global, private, deltaHasOwnerDiff bool
	full, delta, publicDelta          []byte
	base                              uint64
	physical                          *physicalCopy
	inline                            [160]byte
}

// A replica is a read-only registry projection, with no simulation interfaces.
// The backend's predicted pose never overwrites the accepted network sample.
type replica struct {
	sample             *sample
	auth               *authoritySlot
	dirtyHandle        *registry.DirtyHandle
	dirty, incremental bool
	lastPublic         []byte
	local              localBody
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
func (r *replica) PublicReplicationMask(m uint64) uint64 { return m & 1 }
func (r *replica) BindDirtyHandle(h *registry.DirtyHandle) bool {
	r.dirtyHandle = h
	return h != nil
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
	s := r.sample
	if r.incremental {
		if !s.deltaHasOwnerDiff {
			r.lastPublic = nil
			return append(dst, s.delta...), replicaMaskSame, nil
		}
		if len(s.publicDelta) == 0 {
			r.lastPublic = nil
			return append(dst, s.delta...), replicaMaskPrivateOnly, nil
		}
		r.lastPublic = s.publicDelta
		return append(dst, s.delta...), replicaMaskDiff, nil
	}
	if !s.private {
		r.lastPublic = nil
		return append(dst, s.full...), replicaMaskSame, nil
	}
	r.lastPublic = s.State
	return append(dst, s.full...), replicaMaskDiff, nil
}
func (r *replica) Golem_AppendDeltaMask(dst []byte, mask uint64) ([]byte, error) {
	if mask == 0 {
		return dst, nil
	}
	return append(dst, r.lastPublic...), nil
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
	last      *sample
	peersMask uint64
	peers     map[WorkerID]bool // overflow for WorkerID >= 64
	retry     bool
}

func (p *publication) hasPeer(id WorkerID) bool {
	if uint(id) < 64 {
		return p.peersMask&(uint64(1)<<uint(id)) != 0
	}
	return p.peers[id]
}

func (p *publication) addPeer(id WorkerID) {
	if uint(id) < 64 {
		p.peersMask |= uint64(1) << uint(id)
		return
	}
	if p.peers == nil {
		p.peers = make(map[WorkerID]bool)
	}
	p.peers[id] = true
}

func (p *publication) removePeer(id WorkerID) {
	if uint(id) < 64 {
		p.peersMask &^= uint64(1) << uint(id)
		return
	}
	delete(p.peers, id)
}

func (p *publication) hasAnyPeer() bool {
	return p.peersMask != 0 || len(p.peers) > 0
}

type update struct {
	id              int64
	generation, seq uint64
	value           *sample // nil ends a subscription
}

type pendingPeerUpdate struct {
	pub      *publication
	id       int64
	u        update
	visible  bool
	accepted bool
	merged   bool
}

type replicaTransport interface {
	offer(update) (bool, bool)
	offerBatch([]pendingPeerUpdate)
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
func (q *replicaQueue) offerBatch(batch []pendingPeerUpdate) {
	q.mu.Lock()
	items := q.items
	for i := range batch {
		u := batch[i].u
		old, found := items[u.id]
		if found && (old.generation > u.generation || old.generation == u.generation && old.seq > u.seq) {
			batch[i].accepted = true
			batch[i].merged = true
			continue
		}
		if !found && len(items) >= 4096 {
			batch[i].accepted = false
			batch[i].merged = false
			continue
		}
		items[u.id] = u
		batch[i].accepted = true
		batch[i].merged = found
	}
	q.mu.Unlock()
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
	if w.hasGroupedEntities.Load() {
		w.interestMu.Lock()
		s.group = w.visibility.EntityGroup(id)
		w.interestMu.Unlock()
	}
	s.owner, _ = w.reg.Owner(id)

	scoped, private := e.(registry.OwnerScopedEntity)
	s.private = private

	buf := s.inline[:0]
	fullStart, fullEnd := 0, 0
	pubStart, pubEnd := -1, -1
	deltaStart, deltaEnd := -1, -1
	pubDeltaStart, pubDeltaEnd := -1, -1

	if fa, ok := e.(fullAppender); ok && fa.Golem_DirectFlushSelf() == any(e) {
		fullStart = len(buf)
		buf = fa.Golem_AppendFullUpdate(buf, false)
		fullEnd = len(buf)
		if private {
			pubStart = len(buf)
			buf = fa.Golem_AppendFullUpdate(buf, true)
			pubEnd = len(buf)
		}
	} else {
		data, err := e.FullUpdate()
		if err != nil {
			return nil, err
		}
		fullStart = len(buf)
		buf = append(buf, data...)
		fullEnd = len(buf)
		if private {
			data, err = scoped.PublicFullUpdate()
			if err != nil {
				return nil, err
			}
			pubStart = len(buf)
			buf = append(buf, data...)
			pubEnd = len(buf)
		}
	}

	// Each message includes a shared immutable recovery baseline. A slow peer
	// that missed any intermediate mask can immediately resume from it.
	if d, ok := e.(registry.ReplicationDeltaEntity); ok && prev != nil && prev.owner == s.owner && prev.Generation == gen && prev.Sequence+1 == s.Sequence {
		if mask := d.LastFlushMask(); mask != 0 {
			s.base = prev.Revision
			var err error
			if df, ok := e.(registry.DirectFlushEntity); ok && df.Golem_DirectFlushSelf() == any(e) {
				start := len(buf)
				buf, err = df.Golem_AppendDeltaMask(buf, mask)
				if err != nil {
					return nil, err
				}
				if len(buf) > start {
					deltaStart, deltaEnd = start, len(buf)
				}
				if private {
					pubMask := scoped.PublicReplicationMask(mask)
					if pubMask == mask {
						pubDeltaStart, pubDeltaEnd = deltaStart, deltaEnd
					} else {
						s.deltaHasOwnerDiff = true
						if pubMask != 0 {
							pStart := len(buf)
							buf, err = df.Golem_AppendDeltaMask(buf, pubMask)
							if err != nil {
								return nil, err
							}
							if len(buf) > pStart {
								pubDeltaStart, pubDeltaEnd = pStart, len(buf)
							}
						}
					}
				} else {
					pubDeltaStart, pubDeltaEnd = deltaStart, deltaEnd
				}
			} else {
				var data []byte
				data, err = d.MarshalDeltaMask(mask)
				if err != nil {
					return nil, err
				}
				if data != nil {
					deltaStart = len(buf)
					buf = append(buf, data...)
					deltaEnd = len(buf)
				}
				if private {
					pubMask := scoped.PublicReplicationMask(mask)
					if pubMask == mask {
						pubDeltaStart, pubDeltaEnd = deltaStart, deltaEnd
					} else {
						s.deltaHasOwnerDiff = true
						if pubMask != 0 {
							data, err = d.MarshalDeltaMask(pubMask)
							if err != nil {
								return nil, err
							}
							if data != nil {
								pubDeltaStart = len(buf)
								buf = append(buf, data...)
								pubDeltaEnd = len(buf)
							}
						}
					}
				} else {
					pubDeltaStart, pubDeltaEnd = deltaStart, deltaEnd
				}
			}
		}
	}

	s.full = buf[fullStart:fullEnd:fullEnd]
	if pubStart >= 0 {
		s.State = buf[pubStart:pubEnd:pubEnd]
	} else {
		s.State = s.full
	}
	if deltaStart >= 0 {
		s.delta = buf[deltaStart:deltaEnd:deltaEnd]
	}
	if pubDeltaStart >= 0 {
		s.publicDelta = buf[pubDeltaStart:pubDeltaEnd:pubDeltaEnd]
	}
	var err error
	s.physical, err = w.capturePhysical(e)
	return s, err
}

func (w *Worker) publish() error {
	w.scratch = w.reg.AppendAll(w.scratch[:0])
	defer clear(w.scratch)
	for i := range w.peerOut {
		w.peerOut[i] = w.peerOut[i][:0]
	}
	defer func() {
		for i := range w.peerOut {
			clear(w.peerOut[i])
			w.peerOut[i] = w.peerOut[i][:0]
		}
	}()

	noPhysical := w.physics == nil && w.space0.collision == nil && w.space0.collision3D == nil
	hasGrouped := w.hasGroupedEntities.Load()
	part := w.partition
	wid := w.id
	workers := w.gateway.workers

	for _, e := range w.scratch {
		if _, remote := e.(*replica); remote {
			continue
		}
		id := e.EntityID()
		q := entityPoint(e)
		isGlobal := e.IsGlobal()
		pub := w.published[id]
		safeInterior := !isGlobal && part.isSafeInterior(wid, q)
		if safeInterior {
			if pub == nil {
				continue
			}
		} else {
			dst, inside := part.Locate(q)
			if inside && dst != wid && w.outgoing[id] == nil {
				w.offerMove(id, dst, nil, nil)
			}
		}

		var old *sample
		if pub != nil {
			old = pub.last
			if old != nil && !pub.retry && old.physical == nil && noPhysical && old.Position == q && old.global == isGlobal {
				if v, ok := e.(registry.StateRevisioner); ok && old.Revision == v.StateRevision() {
					group := ""
					if hasGrouped {
						w.interestMu.Lock()
						group = w.visibility.EntityGroup(id)
						w.interestMu.Unlock()
					}
					owner, _ := w.reg.Owner(id)
					if old.owner == owner && old.group == group {
						continue
					}
				}
			}
			pub.retry = false
		}

		var snapshot *sample
		var gen uint64
		queuedAny := false
		for pi, peer := range workers {
			if peer == w {
				continue
			}
			visible := !safeInterior && (isGlobal || part.sees(peer.id, q))
			if !visible && (pub == nil || !pub.hasPeer(peer.id)) {
				continue
			}
			if gen == 0 {
				gen = w.localGen[id]
				if gen == 0 {
					gen = w.AuthorityGeneration(id)
				}
			}
			if pub == nil {
				pub = &publication{}
				w.published[id] = pub
			}
			u := update{id: id, generation: gen, seq: w.tick}
			if visible {
				if snapshot == nil {
					var err error
					snapshot, err = w.capture(e, gen, old)
					if err != nil {
						return fmt.Errorf("publish entity %d: %w", id, err)
					}
				}
				u.value = snapshot
			}
			w.peerOut[pi] = append(w.peerOut[pi], pendingPeerUpdate{pub: pub, id: id, u: u, visible: visible})
			queuedAny = true
		}
		if pub != nil {
			pub.last = snapshot
			if !queuedAny && !pub.hasAnyPeer() {
				delete(w.published, id)
			}
		}
	}

	var updates, coalesced, retries uint64
	for pi, batch := range w.peerOut {
		if len(batch) == 0 {
			continue
		}
		peer := workers[pi]
		peer.inbox.offerBatch(batch)
		peerID := peer.id
		for i := range batch {
			item := &batch[i]
			if !item.accepted {
				item.pub.retry = true
				retries++
				continue
			}
			if item.merged {
				coalesced++
			}
			updates++
			if item.visible {
				item.pub.addPeer(peerID)
			} else {
				item.pub.removePeer(peerID)
				if !item.pub.retry && !item.pub.hasAnyPeer() {
					delete(w.published, item.id)
				}
			}
		}
	}
	if updates > 0 {
		w.counters.updates.Add(updates)
	}
	if coalesced > 0 {
		w.counters.coalesced.Add(coalesced)
	}
	if retries > 0 {
		w.counters.retries.Add(retries)
	}
	return nil
}

func (w *Worker) forget(id int64) {
	if slot := w.gateway.authoritySlot(id); slot != nil {
		slot.state.Store(nil)
	}
	w.gateway.owners.Delete(id)
	delete(w.localGen, id)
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
		var slot *authoritySlot
		var ap *authority
		if r != nil && r.auth != nil {
			if cur := r.auth.state.Load(); cur != nil && cur.worker != w && cur.generation == u.generation {
				slot = r.auth
				ap = cur
			}
		}
		if ap == nil {
			slot = w.gateway.authoritySlot(id)
			if slot == nil {
				continue
			}
			ap = slot.state.Load()
			if ap == nil || ap.worker == nil || ap.worker == w || ap.generation != u.generation {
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
		} else if err := w.acceptSample(u.value, slot); err != nil {
			return err
		}
	}
	if w.physics != nil && len(batch) > 0 {
		if err := w.physics.world.Synchronize(); err != nil {
			return err
		}
	}
	for id, r := range w.replicas {
		var ap *authority
		if r.auth != nil {
			ap = r.auth.state.Load()
		}
		if ap == nil {
			if err := w.dropReplica(id, true); err != nil {
				return err
			}
			continue
		}
		if ap.generation == r.sample.Generation && ap.worker != nil {
			continue
		}
		// A transfer can overtake a pending exit from the previous authority.
		if ap.worker == nil || ap.lifetime > r.sample.Generation ||
			ap.generation > r.sample.Generation && !r.sample.global && !w.partition.sees(w.id, ap.landing) {
			if err := w.dropReplica(id, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *Worker) acceptSample(s *sample, slot *authoritySlot) error {
	id := s.ID
	r := w.replicas[id]
	var prev *sample
	if r == nil {
		r = &replica{sample: s, auth: slot}
		if err := w.reg.AddWithoutSpawn(r); err != nil {
			return err
		}
		w.replicas[id] = r
	} else {
		prev = r.sample
		if prev.Generation > s.Generation || prev.Generation == s.Generation && prev.Sequence >= s.Sequence {
			return nil
		}
		r.auth = slot
		if prev.global != s.global {
			w.reg.Withdraw(id, false)
			r.sample = s
			r.dirty = false
			r.incremental = false
			if err := w.reg.AddWithoutSpawn(r); err != nil {
				return err
			}
		} else {
			r.incremental = prev.Generation == s.Generation && prev.Revision == s.base && s.delta != nil && !r.dirty
			r.dirty = r.dirty || prev.Revision != s.Revision || prev.owner != s.owner || prev.Generation != s.Generation || !slices.Equal(s.full, prev.full)
			r.sample = s
			if r.dirty && r.dirtyHandle != nil {
				r.dirtyHandle.Mark()
			}
		}
	}
	if prev == nil {
		if s.owner != 0 {
			w.reg.SetOwner(id, s.owner)
		}
		if s.group != "" || w.hasGroupedEntities.Load() {
			w.interestMu.Lock()
			w.visibility.SetEntityGroup(id, s.group)
			w.hasGroupedEntities.Store(w.visibility.HasGroupedEntities())
			w.interestMu.Unlock()
		}
	} else {
		if prev.owner != s.owner {
			w.reg.SetOwner(id, s.owner)
		}
		if prev.group != s.group {
			w.interestMu.Lock()
			w.visibility.SetEntityGroup(id, s.group)
			w.hasGroupedEntities.Store(w.visibility.HasGroupedEntities())
			w.interestMu.Unlock()
		}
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
	if w.hasGroupedEntities.Load() {
		w.interestMu.Lock()
		w.visibility.RemoveEntity(id)
		w.hasGroupedEntities.Store(w.visibility.HasGroupedEntities())
		w.interestMu.Unlock()
	}
	return nil
}
