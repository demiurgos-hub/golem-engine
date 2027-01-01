package golem

import (
	"github.com/demiurgos-hub/golem-engine/golem/interest"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// Only frozen spatial views miss ordinary publications. Index the local
// replication pass, since a remote reset ID can arrive long after allocation.
// Both maps are tick-owned and empty while all views have live anchors.
type frozenMovement struct {
	pass   uint64
	since  map[int64]uint64
	resets map[int64]uint64
}

// Called with interestMu held, after the diff and before delivery.
func (s *Server) captureFrozenViews() {
	f := &s.frozenMovement
	for sid := range f.since {
		if !s.interest.ViewFrozen(sid) {
			delete(f.since, sid)
		}
	}
	f.pass++
	for sid := range s.interest.FrozenViews() {
		if f.since == nil {
			f.since = make(map[int64]uint64)
		}
		if f.since[sid] == 0 {
			f.since[sid] = f.pass
		}
	}
	if len(f.since) == 0 && len(f.resets) != 0 {
		clear(f.resets)
	}
}

// A full handoff or a reset can be the last publication before the
// entity stops. Remember it even if no subsequent setter runs.
func (s *Server) recordFrozenResets(result *registry.FlushResult) {
	f := &s.frozenMovement
	if len(f.since) == 0 {
		return
	}
	for _, id := range result.Removals {
		delete(f.resets, id)
	}
	for _, id := range result.MovementResets {
		f.record(id)
	}
	for _, id := range result.SpawnIDs {
		delete(f.resets, id)
		e, _ := s.reg.Get(id)
		if m, ok := e.(registry.MovementPublication); ok {
			if _, reset, _ := m.Golem_MovementPublication(); reset != 0 {
				f.record(id)
			}
		}
	}
}

func (f *frozenMovement) record(id int64) {
	if f.resets == nil {
		f.resets = make(map[int64]uint64)
	}
	f.resets[id] = f.pass
}

func (s *Server) needsMovementRepair(sid, id int64) bool {
	f := &s.frozenMovement
	if since := f.since[sid]; since == 0 || f.resets[id] < since {
		return false
	}
	e, ok := s.reg.Get(id)
	return ok && !e.IsGlobal()
}

// A retry could read a pose newer than the missed reset.
func (s *Server) discardFrozenRetries(sid int64, t *eventualStateTracker) {
	for id := range t.dirtySet {
		if s.needsMovementRepair(sid, id) {
			t.clearDirty(id)
		}
	}
}

// On thaw promote only missed resets from stayed to retained enters. This
// both preserves hysteresis and orders the repair ahead of newer datagrams.
func (s *Server) resumeMovementView(sid int64, d *interest.Diff) {
	if d == nil {
		return
	}
	keep := d.Stayed[:0]
	for _, id := range d.Stayed {
		if s.needsMovementRepair(sid, id) {
			d.Entered = append(d.Entered, id)
			if s.foiOrphanKnown[sid] == nil {
				s.foiOrphanKnown[sid] = make(map[int64]uint64)
			}
			s.foiOrphanKnown[sid][id] = 0
		} else {
			keep = append(keep, id)
		}
	}
	d.Stayed = keep
}
