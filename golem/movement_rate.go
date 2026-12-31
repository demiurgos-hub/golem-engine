package golem

import "github.com/demiurgos-hub/golem-engine/golem/registry"

// MovementSampleDue reports whether generated replication should publish this
// entity's pending movement now. Detached entities retain manual flush semantics.
func (s *Server) MovementSampleDue(id int64, hz int) bool {
	if s == nil || hz >= s.config.TickRate {
		return true
	}
	tick := s.replicationTick.Load()
	if tick == 0 {
		return true
	}
	// Offset the periodic integer accumulator by ID. Consecutive IDs
	// distribute evenly over all ticks, including at non-divisor rates.
	sim := uint64(s.config.TickRate)
	return ((tick+uint64(id))%sim)*uint64(hz)%sim < uint64(hz)
}

type scheduledMovement interface {
	Golem_MovementMask() uint64
	registry.MovementPublication
}

// A retry for an older pose reads current values. Include the whole group,
// even if only one axis was lost, without draining the scheduled dirty bits.
func coherentMovementMask(e Entity, mask uint64) uint64 {
	m, ok := e.(scheduledMovement)
	if !ok {
		return mask
	}
	group := m.Golem_MovementMask()
	fields := mask & group
	if fields == 0 || fields == group {
		return mask
	}
	// Wrappers also come through here for ordinary compact records. Keep
	// those sparse when the flush already covers every requested pose bit.
	if d, ok := e.(registry.ReplicationDeltaEntity); ok && fields&^d.LastFlushMask() == 0 {
		return mask
	}
	return mask | group
}

// A lost final sample may be the only remaining work in blind broadcast.
func (s *Server) pendingMovementRetry() bool {
	for _, t := range s.eventualDirtyTrackers {
		for id, ch := range t.dirtySet {
			if e, ok := s.reg.Get(id); ok {
				if m, ok := e.(scheduledMovement); ok && (ch.full || ch.mask&m.Golem_MovementMask() != 0) {
					return true
				}
			}
		}
	}
	return false
}

// Only rate-enabled generated bindings participate in automatic resets.
func resetTeleportedMovement(e Entity) {
	if m, ok := e.(interface {
		scheduledMovement
		ResetMovementInterpolation()
	}); ok {
		m.ResetMovementInterpolation()
	}
}

func movementSnap(e Entity) bool {
	if m, ok := e.(scheduledMovement); ok {
		_, _, snap := m.Golem_MovementPublication()
		return snap
	}
	return false
}
