package golem

import (
	"sync/atomic"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// MovementTiming carries independent source times and the last translation hold.
type MovementTiming = registry.MovementTiming

// MovementBaseline records full-state timing and its matching entity revision.
type MovementBaseline = registry.MovementBaseline

var movementResetID atomic.Uint64

// NextMovementReset allocates a process-wide ordered movement barrier ID for generated entities.
// Zero denotes an entity with no barriers in this session.
func NextMovementReset() uint64 { return movementResetID.Add(1) }

// AppendMovementLag attaches an optional timing exception to a movement delta.
func AppendMovementLag(dst []byte, lag uint64, compact bool) []byte {
	return registry.AppendLag(dst, lag, compact)
}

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
	// SplitMix64 breaks up regular strides (e.g. every third ID is a
	// monster) before phasing the integer frequency accumulator.
	x := uint64(id) + 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	phase := x ^ (x >> 31)
	sim := uint64(s.config.TickRate)
	return ((tick%sim+phase%sim)%sim)*uint64(hz)%sim < uint64(hz)
}

type scheduledMovement interface {
	Golem_MovementMask() uint64
	registry.MovementPublication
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

// Only movement-enabled generated bindings participate in automatic resets.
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

type movementCover struct{ pending, group uint64 }

func deferredMovement(e Entity) movementCover {
	if m, ok := e.(interface{ Golem_DeferredMovement() (uint64, uint64) }); ok {
		pending, group := m.Golem_DeferredMovement()
		return movementCover{pending, group}
	}
	if r, ok := e.(*replica); ok && r.incremental {
		return r.sample.cover
	}
	return movementCover{}
}

// A newer health revision may overtake an older pose, even when both
// packets are acknowledged. Omit only movement guaranteed to be published
// again, even if the entity stops now. Never subtract from the actual change
// (including a loss retry). Read one immutable flush decision per entity.
func (s *Server) movementOverlap(id int64, mask, outstanding uint64) uint64 {
	if outstanding&^mask == 0 {
		return outstanding
	}
	cover, hit := s.movementCovers[id]
	if !hit {
		if e, ok := s.reg.Get(id); ok {
			cover = deferredMovement(e)
		}
		if s.movementCovers == nil {
			s.movementCovers = make(map[int64]movementCover)
		}
		s.movementCovers[id] = cover
	}
	if mask&cover.group == 0 && (outstanding&cover.group)&^cover.pending == 0 {
		return outstanding &^ cover.group
	}
	return outstanding
}
