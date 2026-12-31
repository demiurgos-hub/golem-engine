package golem

import (
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// Only exact, immutable projections can be replayed. A mask merged by the
// tracker can refer to fields missing from the newest sample. In that case
// the full state is the only encoding known to cover the loss.
func (r *replica) eventualFrame(s *Server, ch eventualStateChange) eventualStateFrame {
	v := r.sample
	mask, record, full := v.mask, v.compact, v.full
	if ch.public {
		mask, record, full = v.publicMask, v.publicCompact, v.State
		if !ch.full && ch.mask&v.publicFields == 0 {
			return eventualStateFrame{}
		}
	}
	reason := r.reason
	if !ch.full {
		switch {
		case !r.incremental || ch.mask != mask:
			reason = replicaRecovery
		case ch.stream:
			delta := v.delta
			if ch.public {
				delta = v.publicDelta
			}
			return eventualStateFrame{stream: s.listener.Wrap(delta), replica: replicaDelta}
		case len(record) == 0:
			reason = replicaUnsupported
		case !s.replicaRecordFits(record):
			reason = replicaOversized
		default:
			return eventualStateFrame{age: golemnet.MovementAge(s.movementBatch, v.movementTick), datagram: record, payloadLen: golemnet.CompactStateDatagramFramePayloadLen(record), fitsDatagram: true, replica: replicaDelta}
		}
	}
	return eventualStateFrame{stream: s.listener.Wrap(full), replica: reason}
}

// Replicas participate in the ordinary dirty queue. Its non-direct compact
// slots initially point to the fallback path. Promote eligible immutable
// records once per slot, before the first recipient sees the slab.
func (s *Server) prepareReplicaCompacts(slab *tickSlab, gen uint32) {
	if s.worker == nil {
		return
	}
	for id, r := range s.worker.replicas {
		slot, ok := s.interest.LookupSlot(id)
		if !ok {
			continue
		}
		sh := &s.slotCompactHot[slot]
		if sh.Gen != gen || sh.ID != id || !r.incremental {
			continue
		}
		v := r.sample
		sh.Mask = v.mask
		different := v.publicMask != v.mask
		separate := different && v.publicMask != 0
		if !s.replicaRecordFits(v.compact) || separate && !s.replicaRecordFits(v.publicCompact) {
			// A large owner record does not force the public projection onto
			// the stream. The fallback resolver budgets the selected view.
			continue
		}
		off := len(slab.buf)
		age := golemnet.MovementAge(s.movementBatch, v.movementTick)
		slab.buf = golemnet.AppendMovementFrame(slab.buf, v.compact, age)
		sh.AuthOff = uint32(off)
		sh.AuthLenFlags = replicaSlot | registry.PackSlotCompactFlags(uint32(len(slab.buf)-off), false, different, separate)
		if separate {
			off = len(slab.buf)
			slab.buf = golemnet.AppendMovementFrame(slab.buf, v.publicCompact, age)
			s.slotCompactOwner[slot] = registry.SlotCompactOwner{PubMask: v.publicMask, PubOff: uint32(off), PubLen: uint32(len(slab.buf) - off)}
		}
	}
}

func (s *Server) replicaRecordFits(record []byte) bool {
	return len(record) != 0 && golemnet.CompactStateDatagramFramePayloadLen(record) <= golemnet.MovementPayloadBudget(s.movementBatch != 0)
}
