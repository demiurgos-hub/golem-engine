package golem

import (
	"fmt"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// compactDeltaForMask returns a compact record for the current values in mask.
func (s *Server) compactDeltaForMask(entityID int64, mask uint64) ([]byte, error) {
	if mask == 0 {
		return nil, nil
	}
	e, ok := s.reg.Get(entityID)
	if !ok {
		return nil, nil
	}
	return compactDeltaForEntity(e, entityID, mask)
}

func compactDeltaForEntity(e Entity, entityID int64, mask uint64) ([]byte, error) {
	if mask == 0 {
		return nil, nil
	}
	if dc, ok := e.(registry.DirectCompactFlushEntity); ok && any(e) == dc.Golem_DirectFlushSelf() {
		var stack [128]byte
		out, err := dc.Golem_AppendCompactDeltaMask(stack[:0], mask)
		if err != nil {
			return nil, fmt.Errorf("compact delta for entity %d mask %d: %w", entityID, mask, err)
		}
		if len(out) == 0 {
			return nil, nil
		}
		return append([]byte(nil), out...), nil
	}
	d, ok := e.(registry.CompactReplicationDeltaEntity)
	if !ok {
		return nil, nil
	}
	data, err := d.MarshalCompactDeltaMask(mask)
	if err != nil {
		return nil, fmt.Errorf("compact delta for entity %d mask %d: %w", entityID, mask, err)
	}
	return data, nil
}

// appendCompactDeltaForEntity appends a compact record directly into dst when e
// implements DirectCompactFlushEntity without intermediate allocations. It
// returns (out, true, nil) when compact data was written, or (dst, false, nil)
// when e does not support compact deltas or produced empty bytes.
func appendCompactDeltaForEntity(e Entity, entityID int64, mask uint64, dst []byte) ([]byte, bool, error) {
	if mask == 0 {
		return dst, false, nil
	}
	if dc, ok := e.(registry.DirectCompactFlushEntity); ok && any(e) == dc.Golem_DirectFlushSelf() {
		start := len(dst)
		out, err := dc.Golem_AppendCompactDeltaMask(dst, mask)
		if err != nil {
			return dst[:start], false, fmt.Errorf("compact delta for entity %d mask %d: %w", entityID, mask, err)
		}
		return out, len(out) > start, nil
	}
	d, ok := e.(registry.CompactReplicationDeltaEntity)
	if !ok {
		return dst, false, nil
	}
	data, err := d.MarshalCompactDeltaMask(mask)
	if err != nil {
		return dst, false, fmt.Errorf("compact delta for entity %d mask %d: %w", entityID, mask, err)
	}
	if len(data) == 0 {
		return dst, false, nil
	}
	return append(dst, data...), true, nil
}
