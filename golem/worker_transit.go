package golem

import (
	"errors"
	"slices"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
)

// All data below changes hands at publish and again on return. The source
// retains only its queue entry and service parking records until settlement.
type transferPayload struct {
	detector         []detectorRecord
	planar           collision.MigrationImage
	registered       map[int64]bool
	layers           bool
	witnesses        map[int64]contactIdentity
	projected        []*sample
	assembly         *assemblyImage
	contacts         *physicsContactHistory
	routes           []routeIntent
	triggers, solids contactPairs
	tx               *workerTransfer
	records          []traveler
	groups           []*authorityGroup
	surroundings     []*sample
}
type traveler struct {
	owner       int64
	owned       bool
	group       string
	avatar      *sessionView
	retained    bool
	publication *publication
}

func (w *Worker) publishDepartures() {
	for _, m := range w.departures {
		if w.fault != nil {
			return
		}
		if m.status() != queued || m.entity.canceled.Load() || w.gateway.root.messagesStopped.Load() {
			continue
		}
		dst := m.destination
		if m.entity.target == nil && m.entity.traversing() {
			m.entity.release()
			m.entity.canceled.Store(true)
			continue
		}
		if !reserveCount(&dst.arrivals.detached, maxDetached) {
			continue
		}
		if !w.enroll(dst) {
			dst.arrivals.detached.Add(-1)
			continue
		}
		w.arrivals.current.Store(m.id)
		err := w.suspend(m)
		w.arrivals.current.Store(0)
		if err != nil {
			w.settleIncident(dst)
			dst.arrivals.detached.Add(-1)
			m.resolve(err)
			m.entity.release()
			dst.arrivals.reserved.Add(-1)
			if m.data != nil {
				w.returnUnparked(m, err)
			}
			continue
		}
		dst.arrivals.publish(m)
	}
}

func (w *Worker) suspend(m *migration) error {
	h := m.entity
	if err := w.checkSpaceMutable("suspend"); err != nil {
		return err
	}
	if h.traversing() {
		return ErrWorkerBusy
	}
	if err := h.validate(); err != nil {
		return err
	}
	for _, key := range h.component.members {
		if w.outgoing[key.id] != h {
			return ErrAuthority
		}
	}
	tx, err := h.plan(m.destination)
	if err != nil {
		return err
	}
	seeds, err := tx.captureSurroundings()
	if err != nil {
		return err
	}
	data := &transferPayload{tx: tx, records: make([]traveler, len(tx.members)), surroundings: seeds}
	changes := make([]authorityChange, len(tx.members))
	frozen := make([]*sample, len(tx.members))
	for i, k := range tx.members {
		old := w.gateway.authority(k.id)
		c := w.nextAuthority(k.id, old, entityPoint(k.entity))
		c.next.worker, c.next.transit = nil, m
		changes[i] = c
		s, err := w.capture(k.entity, c.next.generation, nil)
		if err != nil {
			return err
		}
		s.physical = nil
		frozen[i] = s
	}
	w.transferring = true
	w.notifying = tx
	defer w.finishTransfer()
	defer func() { w.notifying = nil }()
	if err := w.parkServices(m, data, changes[0].next.revoked); err != nil {
		return err
	}
	if len(w.triggerPairs)+len(w.solidPairs) > 0 {
		data.triggers = make(contactPairs)
		data.solids = make(contactPairs)
		tx.detachContacts(data.triggers, data.solids)
	}
	for i, k := range tx.members {
		rec := &data.records[i]
		rec.publication = w.published[k.id]
		delete(w.published, k.id)
		delete(w.footprint.pending, k.id)
		if g := w.groups[k.id]; g != nil {
			data.groups = append(data.groups, g)
			w.clearGroup(g)
		}
		w.avatarMu.Lock()
		sid, bound := w.avatarSession[k.id]
		if bound {
			rec.retained = w.retainedAvatar[sid]
			w.unlinkAvatarLocked(sid, k.id)
		}
		w.avatarMu.Unlock()
		if bound {
			rec.avatar = w.detachSession(sid)
		}
	}
	w.publishFootprint()
	w.detachMail(m, changes)
	for i, k := range tx.members {
		rec := &data.records[i]
		w.interestMu.Lock()
		rec.owner, rec.owned = w.reg.Owner(k.id)
		rec.group = w.visibility.EntityGroup(k.id)
		w.visibility.RemoveEntity(k.id)
		w.reg.Withdraw(k.id, false)
		w.interestMu.Unlock()
		mustAdopt(w.acceptSample(frozen[i], changes[i].next.revoked))
		w.replicas[k.id].firstFlush = w.tick + 1
	}
	h.release()
	return nil
}

// Publish transit while excluding admission to the old inbox. A sender
// that raced this operation rechecks the generation under that same mutex.
func (w *Worker) detachMail(m *migration, changes []authorityChange) {
	in := w.messaging()
	in.mu.Lock()
	w.gateway.publishAuthority(changes)
	if containsMovingKey(in.pending, m.entity.component.members) {
		keep := in.order[:0]
		for _, key := range in.order {
			if key.lifetime == 0 || w.gateway.authority(key.id).transit != m || w.gateway.authority(key.id).lifetime != key.lifetime {
				keep = append(keep, key)
				continue
			}
			prefix := in.pending[key]
			for _, msg := range prefix {
				if msg.playerInput() {
					in.players--
				}
			}
			m.mail = append(m.mail, prefix...)
			in.count -= len(prefix)
			delete(in.pending, key)
		}
		in.order = keep
		in.ready.Store(in.count != 0)
	}
	in.mu.Unlock()
	if q := in.replies.Load(); q != nil {
		m.replies = w.detachReplies(q, m.entity.component.members, m)
	}
}

func (w *Worker) cancelMember(id int64, a authority) {
	m := a.transit
	in := w.messaging()
	in.mu.Lock()
	if w.gateway.authority(id).transit == m {
		d := memberIdentity{id: id, lifetime: a.lifetime}
		if !slices.Contains(m.deletes, d) {
			m.deletes = append(m.deletes, d)
		}
	}
	in.mu.Unlock()
	m.destination.arrivals.recall(m, ErrAuthority)
}

func (w *Worker) attachMail(m *migration, changes []authorityChange) {
	in := m.entity.source.messaging()
	in.mu.Lock()
	w.gateway.publishAuthority(changes)
	tx := m.data.tx
	tx.deletions = append(tx.deletions, m.deletes...)
	in.mu.Unlock()
	if len(m.mail) != 0 {
		out := w.messaging()
		out.mu.Lock()
		// New admissions may have reached the new inbox before this lock.
		// Insert the captured prefix ahead of them, retaining its reservations.
		newer := make(map[workerMessageKey][]*workerMessage)
		for _, msg := range m.mail {
			if _, seen := newer[msg.key]; !seen {
				suffix, exists := out.pending[msg.key]
				newer[msg.key] = suffix
				if exists {
					out.pending[msg.key] = nil
				}
			}
			out.appendLocked(msg)
		}
		for key, q := range newer {
			out.pending[key] = append(out.pending[key], q...)
		}
		out.mu.Unlock()
		if in != out {
			in.stats.forwarded.Add(uint64(len(m.mail)))
		}
	}
	w.importReplies(m.replies)
}

func (w *Worker) land(m *migration) error {
	data := m.data
	tx := data.tx
	if err := w.checkSpaceMutable("landing"); err != nil {
		return err
	}
	for _, k := range tx.members {
		w.retireObsolete(k.id)
	}
	if w.fault != nil {
		return w.fault
	}
	m.policy = w.admissionRevision.Load()
	w.transferring = true
	defer w.finishTransfer()
	for _, k := range tx.members {
		if a := w.gateway.authority(k.id); a.transit != m || a.lifetime != k.lifetime {
			return ErrAuthority
		}
		if _, ok := w.Get(k.id); ok {
			return ErrAuthority
		}
		if w.admission != nil {
			if err := w.admission(k.id, k.point()); err != nil {
				return err
			}
		}
	}
	if len(w.transferDeletes) != 0 {
		return ErrAuthority
	}
	stages, err := data.stageServices()
	if err != nil {
		return err
	}
	w.install(m, stages, nil, false)
	// Publication is irreversible. A fault after installation must never
	// return a second copy to the source.
	if w.fault != nil {
		if m.entity.tickResult == nil {
			m.entity.complete(w.fault)
		}
		return nil
	}
	c := &m.entity.source.counters
	c.transfers.Add(1)
	elapsed := int64(time.Since(m.started))
	c.latency.Store(elapsed)
	for old := c.longest.Load(); elapsed > old; old = c.longest.Load() {
		if c.longest.CompareAndSwap(old, elapsed) {
			break
		}
	}
	h := m.entity
	if h.tickResult != nil {
		e := w.teleportEntity(h)
		var err error
		if e == nil {
			err = ErrAuthority
		}
		start := time.Now()
		h.tickResult.done(w, e, err)
		m.callbacks += time.Since(start)
	} else {
		h.complete(nil)
	}
	return nil
}

func (w *Worker) install(m *migration, stages transferStages, refusal error, shutdown bool) {
	data := m.data
	tx := data.tx
	changes := make([]authorityChange, len(tx.members))
	ids := make([]int64, len(tx.members))
	for i, k := range tx.members {
		if err := w.dropReplica(k.id, false); err != nil {
			w.failMigration(err)
		}
		q := k.point()
		if refusal != nil {
			q = entityPoint(k.entity)
		}
		changes[i] = w.nextAuthority(k.id, w.gateway.authority(k.id), q)
		ids[i] = k.id
	}
	stages.commit()
	if data.contacts != nil && w.physics != nil {
		tx.shiftPhysicsContacts(data.contacts, w.physics.contactHistory)
	}
	for key, sides := range data.triggers {
		if w.triggerPairs != nil {
			w.triggerPairs[key] |= sides
		}
	}
	for key, sides := range data.solids {
		if w.solidPairs != nil {
			w.solidPairs[key] |= sides
		}
	}
	w.contactIndex = nil
	for i, k := range tx.members {
		rec := data.records[i]
		if rec.owned {
			mustAdopt(w.reg.AddProvisional(k.entity, rec.owner))
		} else {
			mustAdopt(w.reg.AddProvisional(k.entity))
		}
		w.SetEntityVisibilityGroup(k.id, rec.group)
	}
	mustAdopt(w.reg.CommitProvisional(ids...))
	for _, g := range data.groups {
		w.installGroup(g)
	}
	for i, k := range tx.members {
		rec := data.records[i]
		if v := rec.avatar; v != nil {
			w.avatarMu.Lock()
			w.avatarSession[k.id], w.sessionAvatar[v.sid] = v.sid, k.id
			if rec.retained {
				w.retainedAvatar[v.sid] = true
			}
			w.avatarMu.Unlock()
			w.installSession(v)
		}
		pub := rec.publication
		if pub == nil {
			pub = &publication{}
		}
		pub.peers.set(tx.src.id, true)
		pub.peers.set(w.id, false)
		pub.generation = changes[i].next.generation
		pub.visited = 0
		pub.last = nil
		pub.retry = peerSet{}
		w.published[k.id] = pub
		w.includeOutlier(k.id, changes[i].next.landing)
	}
	w.publishFootprint()
	if refusal == nil {
		tx.applyPoses()
	} else if w.physics != nil {
		for _, k := range tx.members {
			if a := w.physics.agents[k.id]; a != nil {
				a.incarnation, _ = w.reg.Incarnation(k.id)
			}
		}
	}
	w.attachMail(m, changes)
	w.notifying = tx
	for _, k := range tx.members {
		if b, ok := k.entity.(ServerBinder); ok {
			b.BindServer(w.Server)
		}
	}
	if refusal == nil {
		if err := tx.installSurroundings(data.surroundings); err != nil {
			w.failMigration(err)
		} else if len(data.surroundings) > 0 {
			w.syncMigration()
		}
	}
	w.transferring = false
	if !shutdown && w.fault == nil {
		start := time.Now()
		stages.after()
		for _, k := range tx.members {
			if refusal == nil && w.arrive != nil {
				w.arrive(k.entity, tx.src.id)
			}
			if refusal != nil && w.returned != nil {
				w.returned(k.entity, m.destination.id, refusal)
			}
		}
		m.callbacks += time.Since(start)
	}
	w.notifying = nil
	if w.fault == nil && refusal == nil && (data.assembly != nil || data.planar != nil || data.detector != nil) {
		for _, k := range tx.members {
			if k.entity.IsGlobal() || tx.src.seesLanding(k.point()) {
				a := w.gateway.authority(k.id)
				if a.worker == w && a.lifetime == k.lifetime {
					s, err := w.capture(k.entity, a.generation, nil)
					if err != nil {
						w.failMigration(err)
					} else {
						// Settlement seeds collision coverage before the next publication.
						// A later sample from the very same tick must supersede this one.
						s.Sequence = 0
						data.projected = append(data.projected, s)
					}
				}
			}
		}
	}
	w.applyMemberDeletes(tx)
}

func (w *Worker) returnUnparked(m *migration, err error) {
	tx := m.data.tx
	if w.returned != nil && w.fault == nil {
		start := time.Now()
		w.notifying = tx
		for _, k := range tx.members {
			w.returned(k.entity, tx.dst.id, err)
		}
		w.notifying = nil
		m.callbacks += time.Since(start)
	}
	w.applyMemberDeletes(tx)
}

func (w *Worker) applyMemberDeletes(tx *workerTransfer) {
	for _, d := range tx.deletions {
		if a := w.gateway.authority(d.id); a.worker == w && a.lifetime == d.lifetime {
			w.DeleteEntity(d.id)
		}
	}
}

func (w *Worker) settleEntities(shutdown bool) {
	batch := w.departures
	if len(batch) == 0 {
		return
	}
	w.departures = nil
	keep := batch[:0]
	for _, m := range batch {
		h := m.entity
		dst := m.destination
		state := m.status()
		if state == offered && (shutdown || m.stalled()) {
			dst.arrivals.recall(m, ErrWorkerUnavailable)
			state = m.status()
		}
		if state == claimed || state == offered {
			keep = append(keep, m)
			continue
		}
		if state == queued && !h.canceled.Load() && !shutdown {
			keep = append(keep, m)
			continue
		}
		w.arrivals.current.Store(m.id)
		start := time.Now()
		switch state {
		case queued:
			w.counters.canceled.Add(1)
			w.handoffStats.Canceled++
			h.release()
			if shutdown && h.tickResult == nil {
				h.complete(ErrServerNotRunning)
			}
		case landed:
			w.finishPark(m, false)
			for _, s := range m.data.projected {
				a := w.gateway.authority(s.ID)
				if a.generation == s.Generation {
					if err := w.acceptSample(s, a.revoked); err != nil {
						w.failMigration(err)
					}
				}
			}

			if len(m.data.projected) > 0 {
				w.syncMigration()
			}
			d := m.finished.Sub(h.start)
			w.handoffStats.Completed++
			w.handoffStats.Latency += d
			w.handoffStats.MaxLatency = max(w.handoffStats.MaxLatency, d)

			if h.tickResult != nil {
				w.teleportCount--
			}
		case returning:
			err := m.failure
			if m.recalled {
				w.counters.recalled.Add(1)
				w.handoffStats.Recalled++
			} else {
				w.handoffStats.Rejected++
			}
			if !m.suspended.IsZero() {
				w.finishPark(m, true)
				w.handoffStats.Restored++
				w.install(m, nil, err, shutdown)
			} else {
				h.release()
			}
			if w.fault != nil {
				err = w.fault
			} else if shutdown {
				err = ErrServerNotRunning
			} else {
				h.reject(dst.id, err)
				if h.target == nil && !errors.Is(err, ErrWorkerUnavailable) {
					if e, ok := w.Get(h.id); ok {
						if w.blocked == nil {
							w.blocked = make(map[int64]refusedCrossing)
						}
						// A stationary obstruction may disappear without moving the lead.
						// Reprobe at most once per second unless placement or policy changes.
						w.blocked[h.id] = refusedCrossing{entityPoint(e), dst.id, m.policy, w.tick + uint64(w.config.TickRate)}
					}
				}
			}
			if (!shutdown && w.fault == nil) || h.tickResult == nil {
				h.complete(err)
			}
		default:
			keep = append(keep, m)
			continue
		}
		if !m.suspended.IsZero() {
			w.settleIncident(dst)
		}
		if state == returning && m.suspended.IsZero() {
			m.state.Store(uint32(settled))
		} else {
			dst.arrivals.release(m)
		}
		w.arrivals.current.Store(0)
		elapsed := time.Since(start)
		if state == returning {
			w.handoffStats.Restoration += elapsed
			w.counters.restore.Add(int64(elapsed))
		} else {
			w.handoffStats.Settlement += elapsed
			w.counters.settle.Add(int64(elapsed))
		}
	}
	clear(batch[len(keep):])
	w.departures = append(keep, w.departures...)
}
