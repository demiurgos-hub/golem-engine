package golem

import (
	"github.com/demiurgos-hub/golem-engine/golem/interest"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// indexCompactSlots marks changes that require normal per-recipient handling.
// An unbound change or a spawn that stayed across ID reuse requires ID lookup.
func (s *Server) indexCompactSlots(result *registry.FlushResult) bool {
	for _, id := range result.SpawnIDs {
		if slot, ok := s.interest.LookupSlot(id); ok && !s.interest.IsFreshThisTick(slot) {
			return false
		}
	}
	for i := range s.flushedMeta {
		m := &s.flushedMeta[i]
		if uint(m.InterestSlot) >= uint(len(s.compactSlots)) {
			return false
		}
		c := &s.compactSlots[m.InterestSlot]
		if c.ID != m.ID || c.Len == 0 {
			*c = registry.CompactSlot{ID: m.ID}
		}
	}
	return true
}

func (s *Server) deliverDatagramArena(result *registry.FlushResult, slab []byte, compact bool, ownership map[int64]ownershipRefresh, resyncs map[int64]map[int64]struct{}) (eventualStateSendStats, error) {
	var total eventualStateSendStats
	if s.compactCache == nil {
		s.compactCache = newEventualStateTickCache()
	}
	defer clear(s.compactCache.frames)
	tick := &replicationTick{replicationScratch: &s.replicationScratch, eventualCache: s.compactCache, entityResyncs: resyncs}
	if !compact {
		s.sessionEntries = s.listener.AppendSessionEntries(s.sessionEntries[:0])
	}
	entries := s.sessionEntries
	compact = compact && s.indexCompactSlots(result)
	indexed := false
	if !compact {
		s.indexDatagramChanges(tick, result)
		indexed = true
		if !tick.ownerScopedDeltas {
			for _, entry := range entries {
				if entry.Transport == golemnet.TransportWebTransport {
					for id, ch := range tick.eventualChanges {
						frame, err := s.eventualPreparedFrameForChange(ch)
						if err != nil {
							return total, err
						}
						tick.eventualFrames[id] = frame
					}
					break
				}
			}
		}
	}

	arena := &s.diffArena
	var wakes golemnet.StreamWakes
	defer wakes.Flush()
	si := 0
	for i := range entries {
		entry := &entries[i]
		sid := entry.ID
		for si < len(arena.Sessions) && arena.Sessions[si].SessionID < sid {
			si++
		}
		if si >= len(arena.Sessions) || arena.Sessions[si].SessionID != sid {
			continue
		}
		span := &arena.Sessions[si]
		si++
		diff := interest.Diff{
			Entered: arena.Entered[span.EnterStart:span.EnterEnd],
			Stayed:  arena.Stayed[span.StayStart:span.StayEnd],
			Exited:  arena.Exited[span.ExitStart:span.ExitEnd],
		}
		if compact && entry.Transport == golemnet.TransportWebTransport {
			t := s.eventualTracker(sid)
			if !t.hasDirty() {
				slots := arena.StayedSlots[span.StayStart:span.StayEnd]
				if s.packCompactSlots(sid, slab, slots) {
					// Lifecycle messages still precede submission. Enter/exit clears
					// may retire old tokens but cannot create fresh dirty changes.
					if len(diff.Entered)+len(diff.Exited) > 0 {
						diff.Stayed = nil
						sent, gone, err := s.deliverReplicationDiff(sid, entry.Transport, diff, tick, nil, replicationFOI, sessionSpacePlan{})
						total.add(sent)
						if err != nil {
							return total, err
						}
						if gone {
							continue
						}
					}
					if changes := s.eventualScratch.pendingChanges; len(changes) > 0 {
						token := s.nextEventualStateToken()
						if err := wakes.SendEventualState(entry.Session, token, s.eventualScratch.payload); err != nil {
							if isDisconnectedSessionSend(err) {
								continue
							}
							return total, err
						}
						t.markSent(token, changes)
						total.datagramBatchedFrames += len(changes)
						total.datagramWirePayloads++
					}
					continue
				}
			}
		}
		if !indexed {
			s.indexDatagramChanges(tick, result)
			indexed = true
		}
		sent, _, err := s.deliverReplicationDiff(sid, entry.Transport, diff, tick, ownership, replicationFOI, sessionSpacePlan{})
		total.add(sent)
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (s *Server) indexDatagramChanges(tick *replicationTick, result *registry.FlushResult) {
	for i, id := range result.DeltaIDs {
		tick.deltaData[id] = result.Deltas[i]
		tick.ownerScopedDeltas = tick.ownerScopedDeltas || s.flushedMeta[i].OwnerScoped
		tick.eventualChanges[id] = s.eventualChangeForDelta(id)
	}
}

// packCompactSlots only commits scratch for a complete single-payload batch.
// On any miss the usual sender handles the entire recipient, including splits.
func (s *Server) packCompactSlots(sid int64, slab []byte, slots []uint32) bool {
	payload := s.eventualScratch.payload[:0]
	changes := s.eventualScratch.pendingChanges[:0]
	for _, slot := range slots {
		c := &s.compactSlots[slot]
		if c.ID == 0 {
			continue
		}
		if c.Mask == 0 {
			return false
		}
		frame := slab[c.Off : c.Off+c.Len]
		if len(payload)+golemnet.CompactStateDatagramFramePayloadLen(frame) > golemnet.EventualStateDatagramPayloadBudget() {
			return false
		}
		payload = golemnet.AppendCompactStateDatagramFrame(payload, frame)
		changes = append(changes, eventualStateChange{id: c.ID, mask: c.Mask, public: c.Scoped && c.Owner != sid})
	}
	s.eventualScratch.payload = payload
	s.eventualScratch.pendingChanges = changes
	return true
}
