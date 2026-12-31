package golem

import (
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/interest"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// Only entities with a published reset need a cursor. Authority generations
// change at handoff, but the Gateway lifetime follows the same game object.
type movementCursor struct{ lifetime, reset uint64 }
type movementView map[int64]movementCursor
type movementDelivery struct {
	sid, id int64
	cursor  movementCursor
}

func (s *Server) movementCursor(e Entity) movementCursor {
	if r, ok := e.(*replica); ok {
		// The authority directory may already name a replacement by the
		// time this Worker submits the previous lifetime's final update.
		return movementCursor{r.sample.resetLifetime, r.sample.lastReset}
	}
	m, ok := e.(registry.MovementPublication)
	if !ok {
		return movementCursor{}
	}
	_, reset, _ := m.Golem_MovementPublication()
	if reset == 0 {
		return movementCursor{}
	}
	id := e.EntityID()
	if s.Partitioned() {
		return movementCursor{s.gateway.authority(id).lifetime, reset}
	}
	inc, _ := s.reg.Incarnation(id)
	return movementCursor{inc, reset}
}

func (s *Server) missedMovementReset(sid, id int64, c movementCursor) bool {
	prev := s.movementViews[sid][id]
	return c.reset != 0 && (prev.lifetime != c.lifetime || prev.reset < c.reset)
}

func (s *Server) needsMovementRepair(sid, id int64) bool {
	e, ok := s.reg.Get(id)
	return ok && s.missedMovementReset(sid, id, s.movementCursor(e))
}

// A retry reads current values, even if the lost packet predates a teleport.
// The retained full state on thaw supersedes the entire retry for that entity.
func (s *Server) discardFrozenRetries(sid int64, t *eventualStateTracker) {
	for id := range t.dirtySet {
		if e, ok := s.reg.Get(id); ok && !e.IsGlobal() && s.missedMovementReset(sid, id, s.movementCursor(e)) {
			t.clearDirty(id)
		}
	}
}

// Commit after submissions. RemoveFOI can run between deciding membership
// and queueing a frame, so use the captured diff rather than the live FOI.
func (s *Server) finishMovementViews(success bool) {
	if success {
		for _, d := range s.movementDeliveries {
			view := s.movementViews[d.sid]
			if d.cursor.reset == 0 {
				delete(view, d.id)
				if len(view) == 0 {
					delete(s.movementViews, d.sid)
				}
				continue
			}
			if view == nil {
				if s.movementViews == nil {
					s.movementViews = make(map[int64]movementView)
				}
				view = make(movementView)
				s.movementViews[d.sid] = view
			}
			if old := view[d.id]; old.lifetime != d.cursor.lifetime || d.cursor.reset > old.reset {
				view[d.id] = d.cursor
			}
		}
	}
	s.movementDeliveries = s.movementDeliveries[:0]
	if len(s.resetBatch.byID) > 0 {
		clear(s.resetBatch.byID)
		clear(s.resetBatch.bySlot)
	}
}

// Index a burst of simultaneous resets once. Looking up each reset in every
// recipient's entire stayed list would be quadratic for group teleports.
type movementResetBatch struct {
	byID   map[int64]movementCursor
	bySlot map[uint32]int64
}

func (s *Server) stageMovementDiff(sid int64, exited, resets, stayed []int64, slots []uint32) {
	if view := s.movementViews[sid]; len(view) > 0 {
		for _, id := range exited {
			if _, tracked := view[id]; tracked {
				s.movementDeliveries = append(s.movementDeliveries, movementDelivery{sid, id, movementCursor{}})
			}
		}
	}
	if len(resets) > 4 {
		batch := &s.resetBatch
		if batch.byID == nil {
			batch.byID = make(map[int64]movementCursor)
			batch.bySlot = make(map[uint32]int64)
		}
		if len(batch.byID) == 0 {
			for _, id := range resets {
				if e, ok := s.reg.Get(id); ok {
					batch.byID[id] = s.movementCursor(e)
					if slot, ok := s.interest.LookupSlot(id); ok {
						batch.bySlot[slot] = id
					}
				}
			}
		}
		for _, id := range stayed {
			if c, ok := batch.byID[id]; ok {
				s.movementDeliveries = append(s.movementDeliveries, movementDelivery{sid, id, c})
			}
		}
		for _, slot := range slots {
			if id, ok := batch.bySlot[slot]; ok {
				s.movementDeliveries = append(s.movementDeliveries, movementDelivery{sid, id, batch.byID[id]})
			}
		}
		return
	}
	for _, id := range resets {
		if slots != nil {
			slot, ok := s.interest.LookupSlot(id)
			if !ok || !slices.Contains(slots, slot) {
				continue
			}
		} else if !slices.Contains(stayed, id) {
			continue
		}
		if e, ok := s.reg.Get(id); ok {
			s.movementDeliveries = append(s.movementDeliveries, movementDelivery{sid, id, s.movementCursor(e)})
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
