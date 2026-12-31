package registry

import (
	"encoding/binary"

	"github.com/demiurgos-hub/golem-engine/golem/pb"
	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

// Only a concrete direct reporter can opt into this method. The ordinary
// compact interface remains sufficient for wrappers and older bindings.
type movementFlusher interface {
	Golem_AppendMovementFlush([]byte, *DirtyHandle) ([]byte, uint64, uint64, error)
}

// MovementPublication identifies generated client flushes independently of
// live revisions. A snap must be resolved as a reliable full state.
type MovementPublication interface {
	Golem_MovementPublication() (sequence, reset uint64, snap bool)
}

// Compact fallback uses a zero mask for full states. Resolve this once per
// wrapper or polled entity, before the per-recipient slot walk.
func compactFallbackMask(e Entity) uint64 {
	if m, ok := e.(MovementPublication); ok {
		if _, _, snap := m.Golem_MovementPublication(); snap {
			return 0
		}
	}
	if d, ok := e.(ReplicationDeltaEntity); ok {
		return d.LastFlushMask()
	}
	return 0
}

// MovementTimer is implemented by generated entities with a movement_sample.
// A zero mask requests full state. The revision fences concurrent writes.
type MovementTimer interface {
	Golem_MovementTime(mask uint64) (tick, revision uint64)
}

// AppendMovement appends network-only metadata to the EntityUpdate envelope.
func AppendMovement(data []byte, tick, mask uint64) []byte {
	if tick == 0 {
		return data
	}
	data = pb.AppendUint64(pb.AppendTag(data, 2047, 0), tick)
	if mask != 0 {
		data = pb.AppendUint64(pb.AppendTag(data, 2046, 0), mask)
	}
	return data
}

// ReplicationFull preserves wrapper overrides and keeps transient timestamps
// out of FullUpdate, which also supplies persistent records.
func ReplicationFull(e Entity, public bool) ([]byte, error) {
	timer, timed := e.(MovementTimer)
	var tick, rev uint64
	if timed {
		tick, rev = timer.Golem_MovementTime(0)
	}
	var data []byte
	var err error
	if public {
		data, err = e.(OwnerScopedEntity).PublicFullUpdate()
	} else {
		data, err = e.FullUpdate()
	}
	if tick != 0 && err == nil && len(data) > 0 {
		if _, after := timer.Golem_MovementTime(0); after == rev {
			// A wrapper may return borrowed, immutable storage.
			data = AppendMovement(data[:len(data):len(data)], tick, 0)
		}
	}
	return data, err
}

// CompactMovementTick fences custom wrappers and concurrent mutations against
// the revision actually encoded in this compact record.
func CompactMovementTick(e Entity, mask uint64, record []byte) uint64 {
	timer, ok := e.(MovementTimer)
	if !ok {
		return 0
	}
	tick, revision := timer.Golem_MovementTime(mask)
	if tick == 0 {
		return 0
	}
	_, n := binary.Uvarint(record)
	if n <= 0 {
		return 0
	}
	rev, n := binary.Uvarint(record[n:])
	if n <= 0 || rev != revision {
		return 0
	}
	return tick
}

func stampCompact(e Entity, batch, mask uint64, frame []byte) {
	netwire.SetMovementAge(frame, netwire.MovementAge(batch, CompactMovementTick(e, mask, frame[4:])))
}
