package golem

import (
	"encoding/binary"
	"fmt"
	"iter"
	"slices"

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
	owner                     int64
	cover                     movementCover
	movementTick              uint64 // source time of the immutable movement delta
	clientSequence, lastReset uint64 // zero sequence for unpaced entities
	resetLifetime             uint64 // authority lifetime that published lastReset

	group                      string
	global                     bool
	pendingReset               bool // early projection of the next forced publication
	full, delta, publicDelta   []byte
	compact, publicCompact     []byte
	mask, publicMask           uint64
	publicFields               uint64
	baseSequence, base         uint64
	replayOf                   uint64 // original publication when a peer subscribes on a quiet tick
	publicBase, publicRevision uint64
	physical                   *physicalCopy
}

// A replica is a read-only registry projection, with no simulation interfaces.
// The backend's predicted pose never overwrites the accepted network sample.
type replica struct {
	firstFlush         uint64 // pending full registration of a suspended projection
	sample             *sample
	timed              *sample // original while sample carries a local untimed reset
	revoked            *authorityFence
	ignoreExitsThrough uint64
	handle             *registry.DirtyHandle
	dirty, incremental bool
	suppressPublic     bool
	flushedSnap        bool
	snapPending        bool // sticky through multiple deliveries before the registry flush
	reason             replicaReason
	local              localBody
}

type replicaReason uint8

const (
	replicaDelta replicaReason = iota + 1
	replicaInitial
	replicaAuthority
	replicaOwnership
	replicaBaseline
	replicaCoalesced
	replicaUnsupported
	replicaOversized
	replicaRecovery
	replicaResync
)

func (r *replica) classify(s *sample) replicaReason {
	prev := r.sample
	baseline := prev.Sequence
	if prev.replayOf != 0 {
		baseline = prev.replayOf
	}
	if s.clientSequence != 0 {
		// Live revisions and source ticks also advance on unpublished poses.
		baseline = prev.clientSequence
	}
	switch {
	case prev.Generation != s.Generation || prev.Authority != s.Authority:
		return replicaAuthority
	case prev.owner != s.owner:
		return replicaOwnership
	case r.dirty || s.baseSequence != 0 && baseline != s.baseSequence:
		return replicaCoalesced
	case prev.Type != s.Type || baseline != s.baseSequence || s.clientSequence == 0 && prev.Revision != s.base ||
		prev.publicRevision != s.publicBase:
		return replicaBaseline
	case s.mask == 0 || len(s.delta) == 0 || s.publicMask != 0 && len(s.publicDelta) == 0:
		return replicaUnsupported
	case s.clientSequence == 0 && s.Revision <= s.base:
		return replicaBaseline
	default:
		return replicaDelta
	}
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

// Golem_MovementPublication exposes reset history for retained viewers.
func (r *replica) Golem_MovementPublication() (uint64, uint64, bool) {
	return r.sample.clientSequence, r.sample.lastReset, r.flushedSnap
}

// Stream full states have no schema mask. These selectors are local to the
// direct stream encoder and must never enter the eventual-state tracker.
const replicaPublic uint64 = 1
const replicaPrivate uint64 = 2

// PublicReplicationMask selects the public view of the current update.
func (r *replica) PublicReplicationMask(m uint64) uint64 {
	if r.incremental && r.sample.mask != 0 {
		return m & r.sample.publicFields
	}
	return m & replicaPublic
}

// BindDirtyHandle connects accepted updates to the local dirty queue.
func (r *replica) BindDirtyHandle(h *registry.DirtyHandle) bool {
	r.handle = h
	return true
}

// Golem_DirectFlushSelf identifies the registered replica for direct encoding.
func (r *replica) Golem_DirectFlushSelf() any { return r }

// Golem_AppendFullUpdate appends the requested immutable full view.
func (r *replica) Golem_AppendFullUpdate(dst []byte, public bool) []byte {
	if public {
		return append(dst, r.sample.State...)
	}
	return append(dst, r.sample.full...)
}

// Golem_AppendFlushUpdate appends a stream change and returns its field mask
// or a pair of view selectors for full states.
func (r *replica) Golem_AppendFlushUpdate(dst []byte, queued *registry.DirtyHandle) ([]byte, uint64, error) {
	if !r.dirty {
		queued.ClearQueued()
		return dst, 0, nil
	}
	r.flushedSnap = r.snapPending
	r.dirty, r.snapPending = false, false
	if r.flushedSnap {
		queued.MovementReset()
	}
	full, public := r.sample.full, r.sample.State
	if r.incremental {
		full, public = r.sample.delta, r.sample.publicDelta
		if r.sample.mask != 0 {
			return append(dst, full...), r.sample.mask, nil
		}
		if len(public) == 0 {
			return append(dst, full...), replicaPrivate, nil
		}
	} else if r.suppressPublic {
		return append(dst, full...), replicaPrivate, nil
	}
	mask := replicaPublic
	if !slices.Equal(full, public) {
		mask |= replicaPrivate
	}
	return append(dst, full...), mask, nil
}

// Golem_AppendDeltaMask appends the public counterpart of a direct flush.
func (r *replica) Golem_AppendDeltaMask(dst []byte, mask uint64) ([]byte, error) {
	if r.PublicReplicationMask(mask) == 0 {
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
	r.flushedSnap = r.snapPending
	r.dirty, r.snapPending = false, false
	if r.incremental {
		return r.sample.delta, nil
	}
	return r.FullUpdate()
}

type publication struct {
	visited    uint64
	generation uint64
	last       *sample
	peers      peerSet
	pending    int
	retry      peerSet
}
type update struct {
	id              int64
	generation, seq uint64
	value           *sample // nil ends a subscription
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

func (w *Worker) replicaCompact(e Entity, mask uint64) ([]byte, error) {
	b, written, err := appendCompactDeltaForEntity(e, e.EntityID(), mask, w.replicaBuffer())
	if err != nil || !written {
		return nil, err
	}
	return w.sealReplica(b), nil
}

type movementProjector interface {
	Golem_MovementProjection() (sequence, reset, sourceTick uint64, pending bool)
}

func (w *Worker) captureDelta(e Entity, s, prev *sample, scoped registry.OwnerScopedEntity) error {
	s.publicFields = ^uint64(0)
	if scoped != nil {
		// Loss can refer to fields absent from this particular flush.
		s.publicFields = scoped.PublicReplicationMask(s.publicFields)
	}
	s.publicRevision = s.Revision
	if m, ok := e.(scheduledMovement); ok {
		if projection, ok := e.(movementProjector); ok {
			var sourceTick uint64
			s.clientSequence, s.lastReset, sourceTick, s.pendingReset = projection.Golem_MovementProjection()
			if sourceTick != 0 {
				// Worker baselines retain the source time. Only receivers that
				// missed this serial strip it, including a coalesced landing.
				s.full = registry.AppendMovement(s.full, sourceTick, 0)
				if scoped != nil {
					s.State = registry.AppendMovement(s.State, sourceTick, 0)
				} else {
					s.State = s.full
				}
			}
		} else {
			s.clientSequence, s.lastReset, _ = m.Golem_MovementPublication()
		}
		if s.lastReset != 0 {
			if prev != nil && prev.Generation == s.Generation && prev.resetLifetime != 0 {
				s.resetLifetime = prev.resetLifetime
			} else {
				s.resetLifetime = w.gateway.authority(s.ID).lifetime
			}
		}
		s.cover = deferredMovement(e)
		s.publicRevision = s.clientSequence
	}
	if prev == nil || prev.Generation != s.Generation || prev.Authority != s.Authority ||
		prev.owner != s.owner || prev.Type != s.Type || prev.Sequence >= s.Sequence {
		return nil
	}
	// Sequence is a source tick, not a publication count. Quiet ticks can
	// be skipped. A skipped publication, even at equal revision, is a gap.
	s.baseSequence, s.base, s.publicBase = prev.Sequence, prev.Revision, prev.publicRevision
	if s.clientSequence != 0 {
		if s.clientSequence == prev.clientSequence {
			// Retain the last immutable delta if the inbox replaces it with a
			// simulation-only update. Never substitute the live pose in it.
			s.baseSequence, s.base, s.publicBase = prev.baseSequence, prev.base, prev.publicBase
			s.publicRevision = prev.publicRevision
			s.mask, s.publicMask = prev.mask, prev.publicMask
			s.delta, s.publicDelta = prev.delta, prev.publicDelta
			s.compact, s.publicCompact = prev.compact, prev.publicCompact
			s.movementTick = prev.movementTick
			return nil
		}
		s.baseSequence = prev.clientSequence
		if prev.pendingReset || s.lastReset != prev.lastReset || s.clientSequence != prev.clientSequence+1 {
			// A correction to an early reset needs the timed full state.
			// The flushed delta still represents the untimed local snap.
			return nil
		}
	} else if s.Revision == prev.Revision {
		s.publicRevision = prev.publicRevision
	}
	fields, ok := e.(interface{ LastFlushMask() uint64 })
	if !ok || s.clientSequence == 0 && s.Revision <= prev.Revision {
		return nil
	}
	s.mask = fields.LastFlushMask()
	if m, ok := e.(interface {
		Golem_MovementEncoding(uint64) (uint64, uint64, uint64)
	}); ok {
		s.mask, _, _ = m.Golem_MovementEncoding(s.mask)
	}
	if s.mask == 0 {
		return nil
	}
	s.publicMask = s.mask & s.publicFields
	if s.publicMask == 0 {
		s.publicRevision = prev.publicRevision
	}
	d, ok := e.(registry.ReplicationDeltaEntity)
	if !ok {
		// A custom reporter may describe private changes without offering
		// mask-based re-encoding. Its owner still needs the full state.
		return nil
	}
	var err error
	if s.delta, err = w.replicaDelta(d, s.mask); err != nil {
		return err
	}
	if w.usesDatagramStateUpdates() {
		if s.compact, err = w.replicaCompact(e, s.mask); err != nil {
			return err
		}
	}
	if w.config.SendMovementSamples && len(s.compact) > 0 {
		s.movementTick = registry.CompactMovementTick(e, s.mask, s.compact)
	}
	if s.publicMask == s.mask {
		s.publicDelta, s.publicCompact = s.delta, s.compact
	} else if s.publicMask != 0 {
		if s.publicDelta, err = w.replicaDelta(d, s.publicMask); err != nil {
			return err
		}
		if w.usesDatagramStateUpdates() {
			s.publicCompact, err = w.replicaCompact(e, s.publicMask)
		}
	}
	return err
}

func (w *Worker) capture(e Entity, gen uint64, prev *sample) (*sample, error) {
	// All four projections, including their sample time, must describe the
	// same revision even when a setter races a wrapper codec.
	if revision, ok := e.(interface {
		scheduledMovement
		registry.StateRevisioner
	}); ok {
		for range registry.MovementEncodeAttempts {
			before := revision.StateRevision()
			v, err := w.captureRevision(e, gen, prev)
			if err != nil || before == revision.StateRevision() {
				return v, err
			}
		}
		return nil, fmt.Errorf("entity %d changed during all %d Worker projection attempts", e.EntityID(), registry.MovementEncodeAttempts)
	}
	return w.captureRevision(e, gen, prev)
}

func (w *Worker) captureRevision(e Entity, gen uint64, prev *sample) (*sample, error) {
	id := e.EntityID()
	s := &sample{ReplicaView: ReplicaView{ID: id, Type: e.TypeName(), Position: entityPoint(e), Generation: gen, Sequence: w.tick, Authority: w.id}, global: e.IsGlobal()}
	if spatial, ok := e.(registry.Spatial3DEntity); ok {
		_, y, _ := spatial.Position3D()
		s.Elevation = float64(y)
	}
	w.interestMu.Lock()
	s.group = w.visibility.EntityGroup(id)
	s.owner, _ = w.reg.Owner(id)
	w.interestMu.Unlock()
	if r, ok := e.(registry.StateRevisioner); ok {
		s.Revision = r.StateRevision()
	}
	var err error
	scoped, private := e.(registry.OwnerScopedEntity)
	if a, ok := e.(fullAppender); ok && a.Golem_DirectFlushSelf() == any(e) {
		s.full = w.sealReplica(a.Golem_AppendFullUpdate(w.replicaBuffer(), false))
		s.State = s.full
		if private {
			s.State = w.sealReplica(a.Golem_AppendFullUpdate(w.replicaBuffer(), true))
		}
	} else {
		data, err := registry.ReplicationFull(e, false)
		if err != nil {
			return nil, err
		}
		s.full = slices.Clone(data)
		s.State = s.full
		if private {
			data, err = registry.ReplicationFull(e, true)
			if err != nil {
				return nil, err
			}
			s.State = slices.Clone(data)
		}
	}
	// Each message includes a shared immutable recovery baseline. A slow peer
	// that missed any intermediate mask can immediately resume from it.
	if err = w.captureDelta(e, s, prev, scoped); err != nil {
		return nil, err
	}
	if private && s.owner != 0 && !w.sessionOwnsEntity(s.owner, id) {
		// A concurrent SetOwner may have advanced the revision while we
		// encoded. Never attach those bytes to the old owner's identity.
		s.owner = 0
		s.delta, s.publicDelta, s.compact, s.publicCompact = nil, nil, nil, nil
		s.publicRevision = s.Revision
	}
	s.physical, err = w.capturePhysical(e)
	return s, err
}

func (w *Worker) publish() error {
	defer w.flushOutboxes()
	w.footprint.publishing.Store(w.tick)
	w.inheritSubscriptions()
	w.refreshFootprints()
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
	w.publishFootprint()
	return nil
}

func (w *Worker) publishEntity(e Entity) error {
	id := e.EntityID()
	q := entityPoint(e)
	dst, inside := w.partition.Locate(q)
	if dst == w.id {
		delete(w.blocked, id)
	}
	if inside && dst != w.id {
		if w.outgoing[id] == nil {
			w.offerCrossing(id, dst)
		}
		if h := w.outgoing[id]; h == nil || h.component.grouped() || w.footprint.published.Load().contains(id) {
			w.footprint.include(id, q)
		}
	}
	pub := w.published[id]
	var old *sample
	if pub != nil {
		pub.visited = w.tick
		old = pub.last
	}
	unchanged := false
	if old != nil && !old.pendingReset && old.physical == nil && w.physics == nil &&
		w.space0.collision == nil && w.space0.collision3D == nil && old.Position == q && old.global == e.IsGlobal() {
		if v, ok := e.(registry.StateRevisioner); ok && old.Revision == v.StateRevision() {
			w.interestMu.Lock()
			group := w.visibility.EntityGroup(id)
			owner, _ := w.reg.Owner(id)
			w.interestMu.Unlock()
			unchanged = old.owner == owner && old.group == group
			if unchanged && old.clientSequence != 0 {
				seq, _, _ := e.(scheduledMovement).Golem_MovementPublication()
				unchanged = seq == old.clientSequence
			}
			if unchanged && pub.retry.empty() && w.footprint.changed.empty() {
				return nil
			}
		}
	}
	var snapshot *sample
	for _, peer := range w.gateway.workers {
		if peer == w {
			continue
		}
		retry := pub != nil && pub.retry.has(peer.id)
		if retry {
			pub.retry.set(peer.id, false)
		} else if unchanged && !w.footprint.changed.has(peer.id) {
			continue
		}
		visible := e.IsGlobal() || w.partition.sees(peer.id, q) ||
			w.footprint.peers != nil && w.footprint.peers[peer.id].sees(q, w.partition.margin)
		subscribed := pub != nil && pub.peers.has(peer.id)
		if !visible && !subscribed || unchanged && !retry && visible && subscribed {
			continue
		}
		// Interior entities need neither publication state nor a shared
		// authority lookup. Adoption replaces this generation before reuse.
		if pub == nil {
			pub = &publication{visited: w.tick, generation: w.AuthorityGeneration(id)}
			w.published[id] = pub
		}
		u := update{id: id, generation: pub.generation, seq: w.tick}
		if visible {
			if snapshot == nil && unchanged {
				// Supersede queued exits without advancing the shared baseline
				// for peers that saw no change. All payloads remain immutable.
				replay := *old
				replay.Sequence, replay.replayOf = w.tick, old.Sequence
				snapshot = &replay
			} else if snapshot == nil {
				var err error
				snapshot, err = w.capture(e, pub.generation, old)
				if err != nil {
					return fmt.Errorf("publish entity %d: %w", id, err)
				}
			}
			u.value = snapshot
		}
		w.queueReplica(peer, u, pub)
	}
	if pub != nil {
		if !unchanged {
			pub.last = snapshot
		}
		if pub.pending == 0 && pub.retry.empty() && pub.peers.empty() {
			delete(w.published, id)
		}
	}
	return nil
}

func (w *Worker) forget(id int64) {
	if c := w.gateway.snapshots.active.Load(); c != nil {
		c.deleted.Store(id, snapshotDeletion{w.id, c.parts[w.id].captured})
	}
	if a, ok := w.gateway.owners.LoadAndDelete(id); ok {
		a.(authority).revoked.revoke()
	}
	delete(w.published, id)
	delete(w.paths, id)
	delete(w.blocked, id)
	if _, ok := w.footprint.pending[id]; ok {
		delete(w.footprint.pending, id)
		w.publishFootprint()
	}
	if h := w.outgoing[id]; h != nil {
		h.canceled.Store(true)
		if m := h.ticket; m != nil {
			m.destination.arrivals.withdraw(m)
		}
		h.release()
		h.complete(ErrAuthority)
	}
}

// Check revocations even on idle ticks. Deletion never relies on space in
// the coalescing update queue. Only a new generation needs a directory read.
func (w *Worker) receiveReplicas() error {
	defer func() {
		w.clearEventualEntities(w.eventualScratch.retiredReplicas)
		w.eventualScratch.retiredReplicas = w.eventualScratch.retiredReplicas[:0]
	}()
	batch := w.inbox.drain()
	defer w.inbox.recycle(batch)
	for _, u := range batch {
		id := u.id
		r := w.replicas[id]
		var revoked *authorityFence
		var source WorkerID
		if r != nil && r.sample.Generation == u.generation {
			revoked = r.revoked
			source = r.sample.Authority
			if r.sample.Sequence >= u.seq || revoked.Load() || u.value == nil && u.seq <= r.ignoreExitsThrough {
				continue
			}
		} else {
			a := w.gateway.authority(id)
			if a.worker == nil || a.worker == w || a.generation != u.generation {
				continue
			}
			revoked = a.revoked
			source = a.worker.id
		}
		if u.value != nil {
			if u.value.ID != id || u.value.Generation != u.generation || u.value.Sequence != u.seq || u.value.Authority != source {
				continue
			}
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
		if err := w.syncMigration(); err != nil {
			return err
		}
	}
	for id, r := range w.replicas {
		if !r.revoked.Load() {
			continue
		}
		a := w.gateway.authority(id)
		// A transfer can overtake a pending exit from the previous authority.
		if a.transit != nil && a.lifetime <= r.sample.Generation {
			continue
		}
		if a.worker == nil || a.lifetime > r.sample.Generation ||
			a.generation > r.sample.Generation && !r.sample.global && !w.seesLanding(a.landing) {
			if err := w.dropReplica(id, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// Generated full states are one framed field plus an optional movement
// timestamp. Keep the immutable state and drop only that trailing metadata.
func snapBaseline(data []byte) []byte {
	tag, n := binary.Uvarint(data)
	if n <= 0 || tag&7 != 2 {
		return data
	}
	size, k := binary.Uvarint(data[n:])
	if k <= 0 || size > uint64(len(data)-n-k) {
		return data
	}
	end := n + k + int(size)
	if next, _ := binary.Uvarint(data[end:]); next == 2047<<3 {
		return data[:end:end]
	}
	return data
}

func (w *Worker) acceptSample(s *sample, revoked *authorityFence) error {
	if revoked.Load() {
		return nil
	}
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
	w.retireObsolete(id)
	if w.fault != nil {
		return w.fault
	}
	register := r == nil
	metadataChanged := register || r.sample.owner != s.owner || r.sample.group != s.group
	landing := !register && r.firstFlush != 0 && r.firstFlush == w.tick
	var timed *sample
	if !register && (r.snapPending || landing && r.flushedSnap ||
		s.lastReset != r.sample.lastReset && s.lastReset != 0) {
		// Residents need the snap. An arriving viewer may already have
		// received it elsewhere and needs the original timed pose instead.
		snap := *s
		snap.full, snap.State = snapBaseline(s.full), snapBaseline(s.State)
		if len(snap.full) != len(s.full) || len(snap.State) != len(s.State) {
			timed = s
		}
		s = &snap
		r.snapPending = true
	}
	if register {
		r = &replica{sample: s, reason: replicaAuthority}
		if err := w.reg.AddWithoutSpawn(r); err != nil {
			return err
		}
		w.replicas[id] = r
	} else if !landing && s.clientSequence != 0 && r.sample.clientSequence == s.clientSequence &&
		(!r.sample.pendingReset || r.sample.Revision == s.Revision) &&
		r.sample.Generation == s.Generation && r.sample.owner == s.owner && r.sample.Type == s.Type {
		// The grid, gameplay and physical projection consume every update.
		// An unchanged early landing and its flush share a publication.
		r.sample = s
	} else {
		prev := r.sample
		r.reason = r.classify(s)
		r.incremental = r.reason == replicaDelta
		// Several private-only publications may have collapsed to one full
		// owner refresh. A skipped public change still needs public recovery.
		latest := s.Revision
		if s.clientSequence != 0 {
			latest = s.clientSequence
		}
		privateOnly := s.publicRevision < latest && prev.publicRevision == s.publicRevision
		if s.Revision == 0 && prev.Revision == 0 {
			// A legacy reporter may provide no revision or field information.
			privateOnly = slices.Equal(prev.State, s.State)
		}
		r.suppressPublic = prev.Generation == s.Generation && prev.owner == s.owner &&
			privateOnly && (!r.dirty || r.suppressPublic)
		if r.snapPending {
			r.incremental, r.suppressPublic = false, false
		}
		r.dirty = r.dirty || prev.clientSequence != s.clientSequence || prev.Revision != s.Revision || prev.owner != s.owner || prev.Generation != s.Generation || !slices.Equal(s.full, prev.full)
		r.sample = s
		if landing {
			// The registry consumes the latest full state on this pass and
			// suppresses dirty reporters for new registrations.
			r.flushedSnap = r.snapPending
			r.dirty, r.snapPending = false, false
		}
		if r.dirty {
			r.handle.Mark()
		}
		if r.reason == replicaAuthority {
			r.ignoreExitsThrough = 0
		}
		if r.reason == replicaAuthority || r.reason == replicaOwnership {
			w.retireReplicaFeedback(id)
		}
	}
	r.timed = timed
	r.revoked = revoked
	if metadataChanged {
		w.interestMu.Lock()
		if register {
			// A new projection can replace a local authority without an
			// interest exit. Retire its feedback before drainMessages sees
			// the new replica. The retained slot gets a full refresh.
			delete(w.ownershipRefresh, id)
			if len(w.eventualTrackers) != 0 {
				if _, retained := w.interest.LookupSlot(id); retained {
					w.retireReplicaFeedback(id)
				}
			}
		}
		w.reg.SetOwner(id, s.owner)
		w.visibility.SetEntityGroup(id, s.group)
		w.interestMu.Unlock()
	}
	return w.correctBody(r)
}

func (w *Worker) dropReplica(id int64, exit bool) error {
	w.retireObsolete(id)
	r := w.replicas[id]
	if r == nil {
		return nil
	}
	err := w.removeCopy(id, r)
	if err != nil {
		w.failMigration(err)
	}
	w.reg.Withdraw(id, exit)
	w.retireReplicaFeedback(id)
	delete(w.replicas, id)
	w.interestMu.Lock()
	w.visibility.RemoveEntity(id)
	w.interestMu.Unlock()
	return err
}
