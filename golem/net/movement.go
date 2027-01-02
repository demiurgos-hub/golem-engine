package net

import "github.com/demiurgos-hub/golem-engine/internal/netwire"

// MovementPayloadBudget reserves the shared trailer for timed batches.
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

// FinishMovementBatch adds the timing trailer to a packed batch.
func FinishMovementBatch(data []byte, batch uint64) []byte {
	return netwire.FinishMovementBatch(data, batch)
}

// SendMovementSlabPrevalidated queues one complete compact record per descriptor.
// The writer adds the shared tick trailer to timed batches in its own scratch.
func (b *StreamWakes) SendMovementSlabPrevalidated(s *Session, token uint64, slab []byte, frames []SlabFrame, owner Releaser, batch uint64) error {
	accepted, err := s.queueEventualSlab(token, slab, frames, owner, b, batch)
	if !accepted && owner != nil {
		owner.Release()
	}
	return err
}
