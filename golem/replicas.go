package golem

import (
	"encoding/binary"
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

	group                              string
	global, private, deltaHasOwnerDiff bool
	full, delta, publicDelta           []byte
	base                               uint64
	physical                           *physicalCopy
	inline                             [72]byte
}

// A replica is a read-only registry projection, with no simulation interfaces.
// The backend's predicted pose never overwrites the accepted network sample.
type replica struct {
	w                  *Worker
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
	ownerLocal := s.owner != 0 && r.w != nil && r.w.localSessions[s.owner] != nil
	if r.incremental {
		if !s.deltaHasOwnerDiff {
			r.lastPublic = nil
			return append(dst, s.delta...), replicaMaskSame, nil
		}
		if !ownerLocal {
			r.lastPublic = nil
			if len(s.publicDelta) == 0 {
				queued.ClearQueued()
				return dst, 0, nil
			}
			return append(dst, s.publicDelta...), replicaMaskSame, nil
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
	if !ownerLocal {
		r.lastPublic = nil
		return append(dst, s.State...), replicaMaskSame, nil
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
	id        int64
	slot      uint32
	last      *sample
	peersMask uint64
	peers     map[WorkerID]bool // overflow for WorkerID >= 64
	retry     bool
	lastSeq   uint64
	cachedGen uint64
	owner     int64
	ownerVer  uint64
	typeName  string
	spatial3D registry.Spatial3DEntity
	revReader registry.StateRevisioner
	scoped    registry.OwnerScopedEntity
	fa        fullAppender
	df        registry.DirectFlushEntity
	deltaEnt  registry.ReplicationDeltaEntity
	private   bool
}

func (p *publication) bindEntity(e Entity, gen uint64) {
	if p.cachedGen == gen {
		return
	}
	p.cachedGen = gen
	p.typeName = e.TypeName()
	p.spatial3D, _ = e.(registry.Spatial3DEntity)
	p.revReader, _ = e.(registry.StateRevisioner)
	p.scoped, p.private = e.(registry.OwnerScopedEntity)
	if fa, ok := e.(fullAppender); ok && fa.Golem_DirectFlushSelf() == any(e) {
		p.fa = fa
	} else {
		p.fa = nil
	}
	if df, ok := e.(registry.DirectFlushEntity); ok && df.Golem_DirectFlushSelf() == any(e) {
		p.df = df
	} else {
		p.df = nil
	}
	p.deltaEnt, _ = e.(registry.ReplicationDeltaEntity)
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

func (w *Worker) setPublished(id int64, pub *publication) {
	pub.id = id
	if _, existed := w.published[id]; !existed {
		w.pubCount[uint64(id)&4095]++
		pub.slot = ^uint32(0)
	}
	w.published[id] = pub
}

func (w *Worker) cachePubSlot(slot uint32, pub *publication) {
	if slot == ^uint32(0) {
		return
	}
	if int(slot) >= len(w.pubBySlot) {
		grown := make([]*publication, int(slot)+64)
		copy(grown, w.pubBySlot)
		w.pubBySlot = grown
	}
	if pub.slot != slot && uint(pub.slot) < uint(len(w.pubBySlot)) && w.pubBySlot[pub.slot] == pub {
		w.pubBySlot[pub.slot] = nil
	}
	pub.slot = slot
	w.pubBySlot[slot] = pub
}

func (w *Worker) deletePublished(id int64) {
	if pub, existed := w.published[id]; existed {
		if uint(pub.slot) < uint(len(w.pubBySlot)) && w.pubBySlot[pub.slot] == pub {
			w.pubBySlot[pub.slot] = nil
		}
		pub.slot = ^uint32(0)
		delete(w.published, id)
		w.pubCount[uint64(id)&4095]--
	}
}

func unwrapEntityFrame(frame []byte) []byte {
	if len(frame) < 2 {
		return nil
	}
	if frame[1] < 0x80 {
		return frame[2:]
	}
	_, n := binary.Uvarint(frame[1:])
	if n <= 0 || 1+n > len(frame) {
		return nil
	}
	return frame[1+n:]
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
	drain() []update
	recycle([]update)
}
type replicaQueue struct {
	mu    sync.Mutex
	list  []update
	spare []update
	byID  map[int64]int // populated lazily only when multiple offers overlap before drain
}

func newReplicaQueue() *replicaQueue { return &replicaQueue{} }

func (q *replicaQueue) ensureIndexLocked(extra int) {
	if q.byID == nil {
		q.byID = make(map[int64]int, len(q.list)+extra)
	}
	if len(q.byID) == 0 && len(q.list) > 0 {
		for i := range q.list {
			q.byID[q.list[i].id] = i
		}
	}
}

func (q *replicaQueue) offer(u update) (bool, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.list) == 0 {
		q.list = append(q.list, u)
		return true, false
	}
	q.ensureIndexLocked(1)
	if idx, found := q.byID[u.id]; found {
		old := q.list[idx]
		if old.generation > u.generation || old.generation == u.generation && old.seq > u.seq {
			return true, true
		}
		q.list[idx] = u
		return true, true
	}
	if len(q.list) >= 4096 {
		return false, false
	}
	q.byID[u.id] = len(q.list)
	q.list = append(q.list, u)
	return true, false
}
func (q *replicaQueue) offerBatch(batch []pendingPeerUpdate) {
	q.mu.Lock()
	if len(q.list) == 0 && len(batch) <= 4096 {
		// Common case: inbox was drained before this batch (unique IDs from one publisher).
		if cap(q.list) < len(batch) {
			q.list = make([]update, 0, len(batch))
		}
		for i := range batch {
			q.list = append(q.list, batch[i].u)
			batch[i].accepted = true
			batch[i].merged = false
		}
		q.mu.Unlock()
		return
	}
	q.ensureIndexLocked(len(batch))
	for i := range batch {
		u := batch[i].u
		if idx, found := q.byID[u.id]; found {
			old := q.list[idx]
			if old.generation > u.generation || old.generation == u.generation && old.seq > u.seq {
				batch[i].accepted = true
				batch[i].merged = true
				continue
			}
			q.list[idx] = u
			batch[i].accepted = true
			batch[i].merged = true
			continue
		}
		if len(q.list) >= 4096 {
			batch[i].accepted = false
			batch[i].merged = false
			continue
		}
		q.byID[u.id] = len(q.list)
		q.list = append(q.list, u)
		batch[i].accepted = true
		batch[i].merged = false
	}
	q.mu.Unlock()
}
func (q *replicaQueue) drain() []update {
	q.mu.Lock()
	items := q.list
	q.list, q.spare = q.spare[:0], nil
	if len(q.byID) > 0 {
		clear(q.byID)
	}
	q.mu.Unlock()
	return items
}
func (q *replicaQueue) recycle(items []update) {
	clear(items)
	q.mu.Lock()
	if cap(items) <= 4096 {
		q.spare = items[:0]
	}
	q.mu.Unlock()
}

func (w *Worker) capture(e Entity, id int64, q Point, isGlobal bool, gen uint64, pub *publication, prev *sample, consecutive bool, ownerVer uint64, preDelta, prePubDelta []byte, preOwnerDiff, hasPreDelta bool) (*sample, error) {
	pub.bindEntity(e, gen)
	s := &sample{ReplicaView: ReplicaView{ID: id, Type: pub.typeName, Position: q, Generation: gen, Sequence: w.tick, Authority: w.id}, global: isGlobal, private: pub.private}
	if pub.spatial3D != nil {
		_, y, _ := pub.spatial3D.Position3D()
		s.Elevation = float64(y)
	}
	if pub.revReader != nil {
		s.Revision = pub.revReader.StateRevision()
	}
	if w.hasGroupedEntities.Load() {
		w.interestMu.Lock()
		s.group = w.visibility.EntityGroup(id)
		w.interestMu.Unlock()
	}
	if pub.ownerVer != ownerVer {
		pub.owner, _ = w.reg.Owner(id)
		pub.ownerVer = ownerVer
	}
	s.owner = pub.owner

	scoped, private := pub.scoped, pub.private
	// When the owning session lives on this Worker, no remote peer has a local
	// owner for this replica, so peers only ever read the public view (s.State).
	// moveSession marks pub.retry=true if that session ever leaves this Worker.
	publicOnly := private && s.owner != 0 && w.localSessions[s.owner] != nil

	buf := s.inline[:0]
	fullStart, fullEnd := 0, 0
	pubStart, pubEnd := -1, -1
	deltaStart, deltaEnd := -1, -1
	pubDeltaStart, pubDeltaEnd := -1, -1

	if pub.fa != nil {
		if publicOnly {
			fullStart = len(buf)
			buf = pub.fa.Golem_AppendFullUpdate(buf, true)
			fullEnd = len(buf)
		} else {
			fullStart = len(buf)
			buf = pub.fa.Golem_AppendFullUpdate(buf, false)
			fullEnd = len(buf)
			if private {
				pubStart = len(buf)
				buf = pub.fa.Golem_AppendFullUpdate(buf, true)
				pubEnd = len(buf)
			}
		}
	} else {
		if publicOnly {
			data, err := scoped.PublicFullUpdate()
			if err != nil {
				return nil, err
			}
			fullStart = len(buf)
			buf = append(buf, data...)
			fullEnd = len(buf)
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
	}

	// Each message includes a shared immutable recovery baseline. A slow peer
	// that missed any intermediate mask can immediately resume from it.
	if pub.deltaEnt != nil && prev != nil && prev.owner == s.owner && prev.Generation == gen && consecutive {
		if hasPreDelta {
			if len(preDelta) > 0 {
				s.base = prev.Revision
				deltaStart = len(buf)
				buf = append(buf, preDelta...)
				deltaEnd = len(buf)
				if !preOwnerDiff {
					pubDeltaStart, pubDeltaEnd = deltaStart, deltaEnd
				} else {
					s.deltaHasOwnerDiff = true
					if len(prePubDelta) > 0 {
						pubDeltaStart = len(buf)
						buf = append(buf, prePubDelta...)
						pubDeltaEnd = len(buf)
					}
				}
			}
		} else if mask := pub.deltaEnt.LastFlushMask(); mask != 0 {
			s.base = prev.Revision
			var err error
			if pub.df != nil {
				start := len(buf)
				buf, err = pub.df.Golem_AppendDeltaMask(buf, mask)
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
							buf, err = pub.df.Golem_AppendDeltaMask(buf, pubMask)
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
				data, err = pub.deltaEnt.MarshalDeltaMask(mask)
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
							data, err = pub.deltaEnt.MarshalDeltaMask(pubMask)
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

func (w *Worker) publishEntity(e Entity, id int64, q Point, isGlobal, safeInterior, noPhysical, hasGrouped bool, ownerVer uint64, slot uint32, tickSlabBuf []byte) error {
	part := w.partition
	wid := w.id
	workers := w.gateway.workers

	if !safeInterior {
		dst, inside := part.Locate(q)
		if inside && dst != wid && w.outgoing[id] == nil {
			w.offerMove(id, dst, nil, nil)
		}
	}

	var pub *publication
	if uint(slot) < uint(len(w.pubBySlot)) {
		if p := w.pubBySlot[slot]; p != nil && p.id == id {
			pub = p
		}
	}
	if pub == nil && w.pubCount[uint64(id)&4095] != 0 {
		pub = w.published[id]
		if pub != nil {
			w.cachePubSlot(slot, pub)
		}
	}
	if safeInterior && pub == nil {
		return nil
	}

	var preDelta, prePubDelta []byte
	var preOwnerDiff, hasPreDelta bool
	if tickSlabBuf != nil && uint(slot) < uint(len(w.slotHot)) {
		sh := w.slotHot[slot]
		if sh.AuthLenFlags == 0 {
			// DirectFlushEntity entities with zero flushed delta on this tick
			// did not mutate state; skip without taking the entity mutex.
			if pub != nil && pub.df != nil && pub.last != nil && !pub.retry && pub.last.physical == nil &&
				noPhysical && pub.last.Position == q && pub.last.global == isGlobal && !hasGrouped && pub.ownerVer == ownerVer {
				pub.lastSeq = w.tick
				return nil
			}
		} else if pub != nil && pub.df != nil {
			authLen := sh.AuthLenFlags & registry.SlotDeltaLenMask
			preDelta = unwrapEntityFrame(tickSlabBuf[sh.AuthOff : sh.AuthOff+authLen])
			preOwnerDiff = sh.AuthLenFlags&registry.SlotDeltaHasOwnerDiff != 0
			if !preOwnerDiff {
				prePubDelta = preDelta
			} else if sh.AuthLenFlags&registry.SlotDeltaHasPub != 0 {
				so := w.slotOwner[slot]
				prePubDelta = unwrapEntityFrame(tickSlabBuf[so.PubOff : so.PubOff+so.PubLen])
			}
			hasPreDelta = true
		}
	}

	var old *sample
	var consecutive bool
	if pub != nil {
		old = pub.last
		consecutive = pub.lastSeq+1 == w.tick
		if !hasPreDelta && old != nil && !pub.retry && old.physical == nil && noPhysical && old.Position == q && old.global == isGlobal {
			if pub.revReader != nil && old.Revision == pub.revReader.StateRevision() {
				group := ""
				if hasGrouped {
					w.interestMu.Lock()
					group = w.visibility.EntityGroup(id)
					w.interestMu.Unlock()
				}
				if pub.ownerVer != ownerVer {
					pub.owner, _ = w.reg.Owner(id)
					pub.ownerVer = ownerVer
				}
				if old.owner == pub.owner && old.group == group {
					pub.lastSeq = w.tick
					return nil
				}
			}
		}
		pub.retry = false
	}

	var snapshot *sample
	var gen uint64
	if pub != nil {
		gen = pub.cachedGen
	}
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
			w.setPublished(id, pub)
			w.cachePubSlot(slot, pub)
		}
		u := update{id: id, generation: gen, seq: w.tick}
		if visible {
			if snapshot == nil {
				var err error
				snapshot, err = w.capture(e, id, q, isGlobal, gen, pub, old, consecutive, ownerVer, preDelta, prePubDelta, preOwnerDiff, hasPreDelta)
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
		if snapshot != nil {
			pub.lastSeq = w.tick
		} else {
			pub.lastSeq = 0
		}
		if !queuedAny && !pub.hasAnyPeer() {
			w.deletePublished(id)
		}
	}
	return nil
}

func (w *Worker) publish() error {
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
	ownerVer := w.reg.OwnerVersion()
	part := w.partition
	wid := w.id
	workers := w.gateway.workers

	var tickSlabBuf []byte
	if w.tickSlab != nil && w.tickSlabTick == w.tick && w.onUpdates == nil {
		tickSlabBuf = w.tickSlab.buf
	}

	usedGrid := false
	if w.gridUpdatedAt == w.tick && w.onUpdates == nil && w.interest != nil {
		hasSafe := part.hasSafe[wid]
		sb := part.safeInterior[wid]
		var ok bool
		w.borderScratch, ok = w.interest.AppendOutsideBox(w.borderScratch[:0], sb.Min.X, sb.Max.X, sb.Min.Y, sb.Max.Y, hasSafe, &w.pubCount)
		if ok {
			usedGrid = true
			defer func() {
				clear(w.borderScratch)
				w.borderScratch = w.borderScratch[:0]
			}()
			for i := range w.borderScratch {
				ge := &w.borderScratch[i]
				if _, remote := ge.Entity.(*replica); remote {
					continue
				}
				q := Point{X: ge.X, Y: ge.Y}
				safeInterior := hasSafe && q.X >= sb.Min.X && q.X <= sb.Max.X && q.Y >= sb.Min.Y && q.Y <= sb.Max.Y
				if err := w.publishEntity(ge.Entity, ge.ID, q, false, safeInterior, noPhysical, hasGrouped, ownerVer, ge.Slot, tickSlabBuf); err != nil {
					return err
				}
			}
		}
	}

	if !usedGrid {
		w.scratch = w.reg.AppendAll(w.scratch[:0])
		defer clear(w.scratch)
		for _, e := range w.scratch {
			if _, remote := e.(*replica); remote {
				continue
			}
			id := e.EntityID()
			q := entityPoint(e)
			isGlobal := e.IsGlobal()
			safeInterior := !isGlobal && part.isSafeInterior(wid, q)
			if safeInterior && w.pubCount[uint64(id)&4095] == 0 {
				continue
			}
			if err := w.publishEntity(e, id, q, isGlobal, safeInterior, noPhysical, hasGrouped, ownerVer, ^uint32(0), nil); err != nil {
				return err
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
					w.deletePublished(item.id)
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
	w.gateway.recordAuthChange(id)
	delete(w.localGen, id)
	w.deletePublished(id)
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
	changes, curVer, covered := w.gateway.readAuthChanges(w.seenAuthVer, w.authChangeBuf[:0])
	w.authChangeBuf = changes[:0]
	hasChanges := len(changes) > 0

	for i := range batch {
		u := batch[i]
		id := u.id
		r := w.replicas[id]
		var slot *authoritySlot
		if covered && r != nil && r.sample.Generation == u.generation && (!hasChanges || !slices.Contains(changes, id)) {
			slot = r.auth
		} else {
			slot = w.gateway.authoritySlot(id)
			if slot == nil {
				continue
			}
			ap := slot.state.Load()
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
	if covered {
		for _, id := range changes {
			r := w.replicas[id]
			if r == nil {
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
	} else {
		for id, r := range w.replicas {
			a := w.gateway.authority(id)
			// A transfer can overtake a pending exit from the previous authority.
			if a.worker == nil || a.lifetime > r.sample.Generation ||
				a.generation > r.sample.Generation && !r.sample.global && !w.partition.sees(w.id, a.landing) {
				if err := w.dropReplica(id, true); err != nil {
					return err
				}
			}
		}
	}
	w.seenAuthVer = curVer
	return nil
}

func (w *Worker) acceptSample(s *sample, slot *authoritySlot) error {
	id := s.ID
	r := w.replicas[id]
	var prev *sample
	if r == nil {
		r = &replica{w: w, sample: s, auth: slot}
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
