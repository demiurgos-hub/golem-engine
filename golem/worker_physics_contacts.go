package golem

import (
	"slices"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// Physics reports transitions for exact collider pairs, often several times
// within a frame. Only a rebuild needs a portable comparison. Keep unowned
// geometry world-local, and distinguish children of the same owned body.
type physicsContactKey struct {
	owners contactPair
	slots  [2]int
	static p.ColliderHandle
	kind   p.ContactKind
}

type nativeContact struct {
	key     physicsContactKey
	flipped bool
}

type physicsContactHistory struct {
	native    map[p.ContactPair]nativeContact
	receivers map[contactIdentity]map[physicsContactKey]p.ContactEvent
	pending   map[physicsContactKey]p.ContactEvent
}

func newPhysicsContactHistory() *physicsContactHistory {
	return &physicsContactHistory{
		native:    make(map[p.ContactPair]nativeContact),
		receivers: make(map[contactIdentity]map[physicsContactKey]p.ContactEvent),
		pending:   make(map[physicsContactKey]p.ContactEvent),
	}
}

// A receiver owns its entire map. Move it only on commit while both Workers
// are quiescent. Another transfer may precede the first destination frame.
func (tx *workerTransfer) movePhysicsContacts() {
	src := tx.src.physics.contactHistory
	var dst *physicsContactHistory
	if tx.dst.physics != nil {
		dst = tx.dst.physics.contactHistory
	}
	tx.shiftPhysicsContacts(src, dst)
}
func (tx *workerTransfer) shiftPhysicsContacts(src, dst *physicsContactHistory) {
	for _, m := range tx.members {
		receiver := contactIdentity{m.id, m.lifetime}
		contacts := src.receivers[receiver]
		if len(contacts) == 0 {
			continue
		}
		delete(src.receivers, receiver)
		if dst != nil {
			dst.receivers[receiver] = contacts
		}
		for key, last := range contacts {
			// DestroyBody queues a cleanup for the old pair. Its two sides
			// may now need independent exits in completely different worlds.
			delete(src.native, last.Pair)
			delete(src.pending, key)
			for _, other := range key.owners {
				if e, stayed := src.receivers[other][key]; stayed {
					src.pending[key] = e
				}
			}
			if dst != nil {
				dst.pending[key] = last
			}
		}
	}
}

type workerContactWorld interface {
	WorkerContactCollider(p.ColliderHandle) (owner int64, index int, ok bool)
}

type workerContactCadence interface {
	WorkerContactAtStart(p.ContactEvent, []p.BodyPath) bool
}

// Newly imported sleeping bodies have no solver manifold. Offer only
// continuing solid pairs, resolved to the current lifetime and child slot.
func (ps *physicsService) restoreRestingContacts() {
	world, ok := ps.world.(interface {
		RestoreWorkerRestingContact(a p.BodyHandle, slotA int, b p.BodyHandle, slotB int)
	})
	if !ok {
		return
	}
	body := func(owner contactIdentity) p.BodyHandle {
		if a := ps.agents[owner.id]; a != nil {
			return a.body
		}
		if r := ps.server.worker.replicas[owner.id]; r != nil {
			return r.local.handle
		}
		return p.BodyHandle{}
	}
	for key := range ps.contactHistory.pending {
		if key.kind != p.SolidContact || key.static != (p.ColliderHandle{}) {
			continue
		}
		a, b := key.owners[0], key.owners[1]
		if live, valid := ps.server.contactPair(a.id, b.id); !valid || live != key.owners {
			continue
		}
		world.RestoreWorkerRestingContact(body(a), key.slots[0], body(b), key.slots[1])
	}
}

func (ps *physicsService) identifyContact(e *p.ContactEvent) (nativeContact, bool) {
	var a, b int
	if world, ok := ps.world.(workerContactWorld); ok {
		if owner, slot, found := world.WorkerContactCollider(e.Pair.A); found {
			e.OwnerA, a = owner, slot
		}
		if owner, slot, found := world.WorkerContactCollider(e.Pair.B); found {
			e.OwnerB, b = owner, slot
		}
	}
	owners, valid := ps.server.contactPair(e.OwnerA, e.OwnerB)
	key := physicsContactKey{owners: owners, slots: [2]int{a, b}, kind: e.Pair.Kind}
	if e.OwnerA > e.OwnerB {
		key.slots = [2]int{b, a}
	}
	if e.OwnerA == 0 {
		key.static = e.Pair.A
	} else if e.OwnerB == 0 {
		key.static = e.Pair.B
	}
	return nativeContact{key, e.OwnerA > e.OwnerB}, valid
}

func (n nativeContact) setOwners(e *p.ContactEvent) {
	e.OwnerA, e.OwnerB = n.key.owners[0].id, n.key.owners[1].id
	if n.flipped {
		e.OwnerA, e.OwnerB = e.OwnerB, e.OwnerA
	}
}

func (ps *physicsService) dispatchPhysicsContacts(result *p.FrameResult) {
	events := result.Events
	h := ps.contactHistory
	if ps.onContact == nil || len(events) == 0 && (h == nil || len(h.pending) == 0) {
		return
	}
	if h == nil {
		ps.onContact(slices.Clone(events))
		return
	}
	w := ps.server.worker
	var exits []p.ContactEvent
	out := make([]p.ContactEvent, 0, len(events))
	for _, e := range events {
		old, known := h.native[e.Pair]
		if e.Phase == p.Exit {
			if !known {
				continue // withdrawn authority or a replica-only pair
			}
			delete(h.native, e.Pair)
			old.setOwners(&e)
			if e.Reason == p.Teleported && old.key.managed() && !ps.closed {
				// A destination proxy or a peer's predicted body was
				// replaced. Wait for the first observation of its successor.
				h.pending[old.key] = e
				continue
			}
			out = h.exit(w, out, old.key, e)
			continue
		}
		var current nativeContact
		var valid bool
		if known {
			old.setOwners(&e)
			current = old
			current.key.owners, valid = ps.server.contactPair(e.OwnerA, e.OwnerB)
		} else {
			current, valid = ps.identifyContact(&e)
		}
		if known && (!valid || old.key != current.key) {
			// A replica can be corrected in place even across numeric ID reuse.
			delete(h.native, e.Pair)
			out = h.exit(w, out, old.key, p.ContactEvent{Pair: e.Pair, OwnerA: e.OwnerA, OwnerB: e.OwnerB,
				Phase: p.Exit, Reason: p.Deleted, Frame: result.ID, Revision: result.Revision, Fraction: e.Fraction})
			known = false
		}
		if !valid {
			continue
		}
		key := current.key
		// Only the first observation of a replacement may inherit a stay.
		// Do not coalesce any later transitions within this accepted frame.
		if last, rebuilding := h.pending[key]; rebuilding {
			delete(h.pending, key)
			if e.Phase == p.Enter {
				if world, ok := ps.world.(workerContactCadence); ok && !world.WorkerContactAtStart(e, result.Paths) {
					// The landing was clear, then motion crossed back in.
					exits = h.exit(w, exits, key, transferExit(last, result))
				} else {
					e.Phase = p.Stay
				}
			}
		} else if !known && e.Phase == p.Stay && key.managed() {
			e.Phase = p.Enter
		}
		local := false
		for _, owner := range key.owners {
			if owner.lifetime == 0 || w.gateway.authority(owner.id).worker != w {
				continue
			}
			local = true
			if h.receivers[owner] == nil {
				h.receivers[owner] = make(map[physicsContactKey]p.ContactEvent)
			}
			h.receivers[owner][key] = e
		}
		if !local && key.managed() {
			continue
		}
		h.native[e.Pair] = current
		out = append(out, e)
	}
	// Even an empty accepted frame settles a teleport out of all contacts.
	// Terminal events carry the last witness, never a repeated solver force.
	for key, last := range h.pending {
		last = transferExit(last, result)
		if ps.closed {
			last.Reason = p.Shutdown
		}
		exits = h.exit(w, exits, key, last)
	}
	if len(exits) != 0 {
		out = append(exits, out...)
	}
	if len(out) > 0 {
		ps.onContact(out)
	}
}

func transferExit(e p.ContactEvent, result *p.FrameResult) p.ContactEvent {
	e.Phase, e.Reason, e.Force = p.Exit, p.Teleported, p.Vec3{}
	e.Frame, e.Revision, e.Fraction = result.ID, result.Revision, 0
	return e
}

func (key physicsContactKey) managed() bool {
	return key.owners[0].lifetime != 0 || key.owners[1].lifetime != 0
}

func (h *physicsContactHistory) exit(w *Worker, out []p.ContactEvent, key physicsContactKey, e p.ContactEvent) []p.ContactEvent {
	delete(h.pending, key)
	visible := !key.managed()
	for _, owner := range key.owners {
		if owner.lifetime == 0 {
			continue
		}
		pairs := h.receivers[owner]
		_, received := pairs[key]
		delete(pairs, key)
		if len(pairs) == 0 {
			delete(h.receivers, owner)
		}
		a := w.gateway.authority(owner.id)
		if a.lifetime == owner.lifetime {
			visible = visible || received && a.worker == w
		} else if a.worker != nil {
			// The numeric ID now addresses a different entity.
			if e.OwnerA == owner.id {
				e.OwnerA = 0
			}
			if e.OwnerB == owner.id {
				e.OwnerB = 0
			}
		}
	}
	if visible {
		return append(out, e)
	}
	return out
}
