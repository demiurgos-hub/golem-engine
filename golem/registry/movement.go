package registry

import (
	"encoding/binary"
	"fmt"

	"github.com/demiurgos-hub/golem-engine/golem/pb"
	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

// MovementEncodeAttempts limits revision retries across custom serializers and
// Worker projections. A serializer that mutates its entity can never converge.
const MovementEncodeAttempts = 32

func unstableMovement(e Entity) error {
	return fmt.Errorf("registry: entity %d changed during all %d movement encoding attempts, check for setters in serializers", e.EntityID(), MovementEncodeAttempts)
}

// Only a concrete direct reporter can opt into this method. The ordinary
// compact interface remains sufficient for wrappers and older bindings.
type movementFlusher interface {
	Golem_AppendMovementFlush([]byte, *DirtyHandle) ([]byte, uint64, uint64, error)
}

// MovementTiming is transient source history captured with the entity revision.
// A stop remains available to a coalesced full state after translation resumes.
type MovementTiming struct {
	Position, Rotation, Stop uint64
	X, Y, Z                  float32
}

// Source selects the newest included pose tick. The optional lag encodes
// the older component (low bit 1 for rotation) and its distance in ticks.
// State-only publications retain their own time but never create pose samples.
func (m MovementTiming) Source(mask, position, rotation, state uint64) (tick, lag uint64) {
	if mask == 0 {
		mask = position | rotation
	}
	if mask&position == 0 {
		if mask&rotation != 0 {
			return m.Rotation, 0
		}
		return state, 0
	}
	if mask&rotation == 0 || m.Position == m.Rotation {
		return m.Position, 0
	}
	if m.Position > m.Rotation {
		return m.Position, (m.Position-m.Rotation)<<1 | 1
	}
	return m.Rotation, (m.Rotation - m.Position) << 1
}

// AppendLag writes an exception only for a mixed-time pose. Compact records
// carry entity ID in the header, leaving body field 1 available for the lag.
func AppendLag(dst []byte, lag uint64, compact bool) []byte {
	if lag == 0 {
		return dst
	}
	if compact {
		return pb.AppendUint64(append(dst, 8), lag)
	}
	return pb.AppendUint64(pb.AppendTag(dst, 2044, 0), lag)
}

// AppendBaseline preserves a stop through a coalesced restart or full repair.
func (m MovementTiming) AppendBaseline(dst []byte, tick, reset, lag uint64) []byte {
	dst = AppendLag(AppendMovementBaseline(dst, tick, reset), lag, false)
	if m.Stop == 0 {
		return dst
	}
	dst = pb.AppendUint64(pb.AppendTag(dst, 2043, 0), m.Stop)
	dst = pb.AppendFloat32(pb.AppendTag(dst, 2042, 5), m.X)
	dst = pb.AppendFloat32(pb.AppendTag(dst, 2041, 5), m.Y)
	return pb.AppendFloat32(pb.AppendTag(dst, 2040, 5), m.Z)
}

// MovementPublication identifies generated client flushes independently of
// live revisions. The barrier changes on a teleport or a translation stop.
// Both require a reliable full state. Only teleports change the wire reset ID.
type MovementPublication interface {
	Golem_MovementPublication() (sequence, barrier uint64, snap bool)
}

// A spawn also publishes the landing pose of transferred entities. Clear
// requests before capture so a write racing the full encoder is never erased.
func spawnFull(e Entity) ([]byte, error) {
	if m, ok := e.(interface{ Golem_BeginMovementSpawn() }); ok {
		m.Golem_BeginMovementSpawn()
	}
	return ReplicationFull(e, false)
}

type movementEncoder interface {
	Golem_MovementEncoding(uint64) (mask, tick, revision uint64)
	Golem_AppendMovementDelta([]byte, uint64, bool) ([]byte, uint64, uint64)
	Golem_MovementMask() uint64
}

// EncodeMovement re-encodes a scheduled movement group at one revision. The
// caller retains the original tracking mask. Custom wrappers keep their codecs.
func EncodeMovement(e Entity, dst []byte, mask uint64, compact bool) (out []byte, resolved, tick uint64, handled bool, err error) {
	m, ok := e.(movementEncoder)
	if !ok || mask&m.Golem_MovementMask() == 0 {
		return dst, mask, 0, false, nil
	}
	if a, ok := e.(DirectFlushEntity); ok && a.Golem_DirectFlushSelf() == any(e) {
		out, resolved, tick = m.Golem_AppendMovementDelta(dst, mask, compact)
		return out, resolved, tick, true, nil
	}
	for range MovementEncodeAttempts {
		fields, sample, rev := m.Golem_MovementEncoding(mask)
		if fields == 0 {
			return dst, 0, 0, true, nil
		}
		var data []byte
		if compact {
			d, ok := e.(CompactReplicationDeltaEntity)
			if !ok {
				return dst, mask, 0, false, nil
			}
			data, err = d.MarshalCompactDeltaMask(fields)
		} else {
			d, ok := e.(ReplicationDeltaEntity)
			if !ok {
				return dst, mask, 0, false, nil
			}
			data, err = d.MarshalDeltaMask(fields)
		}
		if err != nil {
			return dst, mask, 0, true, err
		}
		if _, _, after := m.Golem_MovementEncoding(mask); after == rev {
			return append(dst, data...), fields, sample, true, nil
		}
	}
	return dst, mask, 0, true, unstableMovement(e)
}

// MovementDelta preserves the ordinary mask codec for non-movement updates.
func MovementDelta(e Entity, d ReplicationDeltaEntity, mask uint64) ([]byte, error) {
	if out, _, _, ok, err := EncodeMovement(e, nil, mask, false); ok {
		return out, err
	}
	return d.MarshalDeltaMask(mask)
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

// AppendMovementBaseline attaches the last reset ID only to network full states.
func AppendMovementBaseline(data []byte, tick, reset uint64) []byte {
	data = AppendMovement(data, tick, 0)
	if reset != 0 {
		data = pb.AppendUint64(pb.AppendTag(data, 2045, 0), reset)
	}
	return data
}

type movementBaseline interface {
	Golem_MovementBaseline() (tick, reset, revision uint64)
}

// ReplicationFull preserves wrapper overrides and keeps transient timestamps
// out of FullUpdate, which also supplies persistent records.
func ReplicationFull(e Entity, public bool) ([]byte, error) {
	timer, timed := e.(MovementTimer)
	baseline, paced := e.(movementBaseline)
	components, split := e.(interface {
		Golem_MovementComponents() (MovementTiming, uint64)
	})
	for range MovementEncodeAttempts {
		var tick, reset, rev uint64
		if paced {
			tick, reset, rev = baseline.Golem_MovementBaseline()
		} else if timed {
			tick, rev = timer.Golem_MovementTime(0)
		}
		var times MovementTiming
		var lag uint64
		if split {
			times, lag = components.Golem_MovementComponents()
		}
		var data []byte
		var err error
		if public {
			data, err = e.(OwnerScopedEntity).PublicFullUpdate()
		} else {
			data, err = e.FullUpdate()
		}
		if !paced && tick == 0 || err != nil || len(data) == 0 {
			return data, err
		}
		var after uint64
		if paced {
			_, _, after = baseline.Golem_MovementBaseline()
		} else {
			_, after = timer.Golem_MovementTime(0)
		}
		if after == rev {
			// A wrapper may return borrowed, immutable storage.
			return times.AppendBaseline(data[:len(data):len(data)], tick, reset, lag), nil
		}
		if !paced {
			return data, nil
		}
	}
	return nil, unstableMovement(e)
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

func appendPublicDelta(h *DirtyHandle, dst []byte, mask uint64) ([]byte, error) {
	if h.reset {
		if a, ok := h.direct.(interface{ Golem_AppendFullUpdate([]byte, bool) []byte }); ok {
			return a.Golem_AppendFullUpdate(dst, true), nil
		}
		raw, err := ReplicationFull(h.entity, true)
		return append(dst, raw...), err
	}
	if out, _, _, ok, err := EncodeMovement(h.entity, dst, mask, false); ok {
		return out, err
	}
	return h.direct.Golem_AppendDeltaMask(dst, mask)
}
