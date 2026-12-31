package golem

import golemnet "github.com/demiurgos-hub/golem-engine/golem/net"

// A newer compact can make a generated client discard a delayed stream
// refresh. Even an all-public delta cannot clear formerly private fields.
// One ordered receipt covers a batch of refreshes. Further refreshes wait
// for the next receipt, including when a tracker moves between Workers.
type streamRefresh struct {
	fields uint64 // streamed after the marker, still liable to be overtaken
	phase  refreshPhase
}

type refreshPhase uint8

const (
	refreshQueued refreshPhase = iota + 1
	refreshWaiting
	refreshReceived
)

func (t *eventualStateTracker) refreshEntity(id int64) {
	t.clearEntity(id)
	if t.refreshes == nil {
		t.refreshes = make(map[int64]streamRefresh)
	}
	t.refreshes[id] = streamRefresh{phase: refreshQueued}
	t.receiptNeeded = true
}

func (t *eventualStateTracker) needsStream(id int64, mask uint64) bool {
	if len(t.refreshes) == 0 {
		return false
	}
	r, ok := t.refreshes[id]
	if !ok || r.phase != refreshReceived {
		return ok
	}
	if r.fields&^mask == 0 {
		return false
	}
	// A health-only update can overtake a streamed pose after the receipt
	// only if the next scheduled publication will replace every omitted bit.
	return t.srv == nil || t.srv.movementOverlap(id, mask, r.fields)&^mask != 0
}

// While awaiting a receipt, keep only the affected entities on the stream.
// A later compact must cover fields sent after the marker or guarantee replacement.
func (t *eventualStateTracker) streamed(ch eventualStateChange) {
	if ch.stream && !ch.full {
		r := t.refreshes[ch.id]
		if r.phase == refreshWaiting || r.phase == refreshQueued {
			r.fields |= ch.mask
			t.refreshes[ch.id] = r
			t.clearDirty(ch.id)
			return
		}
	}
	t.refreshEntity(ch.id)
}

// The pair is one logical frame. All clients acknowledge it after processing
// preceding stream frames. Repeating the current space AND transition leaves
// callbacks and datagram event epochs unchanged. SpaceAck travels on the
// ordered stream too, so never issue a second marker until the first returns.
var defaultRefreshMarker = append(WrapSpaceChanged(0, 0), WrapSpaceSettled(0)...)

func (t *eventualStateTracker) sendRefreshMarker(stats *eventualStateSendStats) error {
	if !t.receiptNeeded || t.receiptPending {
		return nil
	}
	s := t.srv
	marker := defaultRefreshMarker
	var transition uint64
	if !s.Partitioned() {
		s.interestMu.Lock()
		space := s.sentSpace[t.sid]
		transition = s.spaceTransitionSeq[t.sid]
		_, gated := s.spaceAckPending[t.sid]
		s.interestMu.Unlock()
		if gated {
			return nil
		}
		if space != 0 || transition != 0 {
			marker = append(WrapSpaceChanged(space, transition), WrapSpaceSettled(transition)...)
		}
	}
	t.receiptNeeded = false
	for id, r := range t.refreshes {
		if r.phase == refreshQueued {
			t.refreshes[id] = streamRefresh{phase: refreshWaiting}
			t.receiptPending = true
		}
	}
	if !t.receiptPending {
		return nil
	}
	t.receiptTransition = transition
	sent, err := s.sendReplicationStream(t.sid, golemnet.TransportWebTransport, [][]byte{marker}, countAfterSend)
	if isDisconnectedSessionSend(err) {
		return nil
	}
	stats.add(sent)
	return err
}

func (t *eventualStateTracker) acknowledgeRefresh(transition uint64) {
	if !t.receiptPending || transition != t.receiptTransition {
		return
	}
	t.receiptPending = false
	if t.receiptNeeded && t.srv != nil && t.srv.interest == nil {
		t.srv.refreshReady = true
	}
	for id, r := range t.refreshes {
		if r.phase == refreshWaiting {
			if r.fields == 0 {
				delete(t.refreshes, id)
			} else {
				r.phase = refreshReceived
				t.refreshes[id] = r
			}
		}
	}
}
