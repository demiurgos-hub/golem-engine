package registry

import "github.com/demiurgos-hub/golem-engine/golem/pb"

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
