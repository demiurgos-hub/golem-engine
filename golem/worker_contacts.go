package golem

// Generation fences asynchronous work, but only a new lifetime breaks an
// overlap. Registry incarnations are local to a Worker after a handoff.
type contactIdentity struct {
	id       int64
	lifetime uint64
}

type contactPair [2]contactIdentity

// Keep one entry per unordered pair, with independent history for each
// receiver. A replica has no bit, even if its own Worker saw the same pair.
type contactPairs map[contactPair]contactSides
type contactSides uint8

const (
	contactA contactSides = 1 << iota
	contactB
)

func (sides contactSides) reverse() contactSides {
	return (sides&contactA)<<1 | (sides&contactB)>>1
}

func (sides contactSides) phase(side contactSides) contactPhase {
	if sides&side != 0 {
		return contactStay
	}
	return contactEnter
}

func (s *Server) contactIdentity(id int64) (contactIdentity, bool) {
	if !s.Partitioned() {
		inc, _ := s.reg.Incarnation(id)
		return contactIdentity{id, inc}, true
	}
	a := s.gateway.authority(id)
	// A peer may delete and reuse the ID after this tick received its
	// samples. An older generation of the same lifetime is still valid.
	if r := s.worker.replicas[id]; r != nil && (a.worker == nil || a.lifetime > r.sample.Generation) {
		return contactIdentity{}, false
	}
	return contactIdentity{id, a.lifetime}, true
}

func (s *Server) contactPair(a, b int64) (contactPair, bool) {
	ids := contactKey(a, b)
	left, okA := s.contactIdentity(ids[0])
	right, okB := s.contactIdentity(ids[1])
	return contactPair{left, right}, okA && okB
}

func (s *Server) contactEndpoint(key contactIdentity, side contactSides) (Entity, contactSides) {
	e, ok := s.reg.Get(key.id)
	if !ok {
		return nil, 0
	}
	if now, valid := s.contactIdentity(key.id); !valid || now != key {
		return nil, 0
	}
	if r, remote := e.(*replica); remote {
		// Never hand out the live registry projection or its private bytes.
		v := r.view()
		return &replica{sample: &sample{ReplicaView: v, global: r.sample.global, full: v.State}}, 0
	}
	return e, side
}

func (s *Server) contactEndpoints(key contactPair) (Entity, Entity, contactSides) {
	a, left := s.contactEndpoint(key[0], contactA)
	b, right := s.contactEndpoint(key[1], contactB)
	return a, b, left | right
}

func init() {
	prepareContactTransfer = stageContactTransfer
}

func stageContactTransfer(tx *workerTransfer) (transferStage, error) {
	src, dst := tx.src, tx.dst
	planar := src != dst && len(src.triggerPairs)+len(src.solidPairs) > 0
	physical := src.physics != nil && src.physics.contactHistory != nil
	if !planar && !physical {
		return transferStage{}, nil
	}
	return transferStage{commit: func() {
		if planar {
			tx.moveContactPairs()
		}
		if physical {
			tx.movePhysicsContacts()
		}
	}}, nil
}

// Index at most once between steps, and only if a handoff needs it. A batch
// of crossings should not scan every unrelated overlap once per entity.
func (tx *workerTransfer) moveContactPairs() {
	src, dst := tx.src, tx.dst
	if src.contactIndex == nil {
		src.contactIndex = make(map[contactIdentity][]contactPair)
		for _, pairs := range [...]contactPairs{src.triggerPairs, src.solidPairs} {
			for key, sides := range pairs {
				for i, receiver := range key {
					if sides&(1<<i) != 0 {
						src.contactIndex[receiver] = append(src.contactIndex[receiver], key)
					}
				}
			}
		}
	}
	for _, m := range tx.members {
		receiver := contactIdentity{m.id, m.lifetime}
		links := src.contactIndex[receiver]
		delete(src.contactIndex, receiver)
		if dst.contactIndex != nil && len(links) != 0 {
			dst.contactIndex[receiver] = links
		}
		for _, key := range links {
			side := contactA
			if receiver == key[1] {
				side = contactB
			}
			src.triggerPairs.move(dst.triggerPairs, key, side)
			src.solidPairs.move(dst.solidPairs, key, side)
		}
	}
}

func (src contactPairs) move(dst contactPairs, key contactPair, side contactSides) {
	sides := src[key]
	if sides&side == 0 {
		return
	}
	if dst != nil {
		dst[key] |= side
	}
	if sides == side {
		delete(src, key)
	} else {
		src[key] = sides &^ side
	}
}
