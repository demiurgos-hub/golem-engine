package net

import (
	"time"

	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

// MovementSamples reports the immutable compact protocol selected at upgrade.
func (s *Session) MovementSamples() bool { return s != nil && s.movement }

// SessionMovementSamples reports v1 capability for the general packing path.
func (l *Listener) SessionMovementSamples(id int64) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.sessions[id].MovementSamples()
}

// MovementPayloadBudget reserves the shared trailer for negotiated clients.
func MovementPayloadBudget(timed bool) int {
	if timed {
		return EventualStateDatagramPayloadBudget() - netwire.MovementTrailerBytes
	}
	return EventualStateDatagramPayloadBudget()
}

// MovementAge computes the compact age code for a frozen replication pass.
func MovementAge(batch, sample uint64) uint16 { return netwire.MovementAge(batch, sample) }

// AppendMovementFrame appends a compact frame with a precomputed sample age.
func AppendMovementFrame(dst, record []byte, age uint16) []byte {
	start := len(dst)
	dst = AppendCompactStateDatagramFrame(dst, record)
	if age != 0 {
		netwire.SetMovementAge(dst[start:], age)
	}
	return dst
}

// FinishMovementBatch adds the negotiated timing trailer to a packed batch.
func FinishMovementBatch(data []byte, batch uint64) []byte {
	return netwire.FinishMovementBatch(data, batch)
}

// SendMovementSlabPrevalidated queues one complete compact record per descriptor.
// The writer projects shared records into the negotiated framing in its own scratch.
func (b *StreamWakes) SendMovementSlabPrevalidated(s *Session, token uint64, slab []byte, frames []SlabFrame, owner Releaser, now time.Time, batch uint64) error {
	accepted, err := s.queueEventualSlab(token, slab, frames, owner, now, b, batch)
	if !accepted && owner != nil {
		owner.Release()
	}
	return err
}
