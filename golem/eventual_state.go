package golem

import (
	"fmt"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

type eventualStateChange struct {
	id     int64
	mask   uint64
	full   bool
	public bool // true = serialize public/redacted payload for non-owners
}

const (
	eventualInFlightFreeLimit  = 64
	eventualInFlightFreeMaxCap = 256
)

type eventualFlight struct {
	token   uint64
	changes []eventualStateChange
}

type eventualStateTracker struct {
	// Conservative membership filter. ACKs may leave stale bits. A matching
	// clear rebuilds it while visiting the surviving in-flight changes.
	inFlightBits [4]uint64
	dirtySet     map[int64]eventualStateChange
	dirtyQueue   []int64
	inFlight     []eventualFlight
	flightIndex  map[uint64]int
	inFlightFree [][]eventualStateChange
	// gated merges changes sent on the stream while a space transition awaits
	// SpaceAck; releaseGated turns them into dirty state. Nil when unused.
	gated map[int64]eventualStateChange
}

type eventualStateFrame struct {
	datagram     []byte
	stream       []byte
	payloadLen   int
	fitsDatagram bool
	// ownerScoped marks frames of OwnerScopedEntity entities, whose private
	// bytes are re-checked against the recipient's ownership before sending.
	ownerScoped bool
}

type eventualPreparedFrame struct {
	change eventualStateChange
	frame  eventualStateFrame
	live   bool
}

type eventualStateSendStats struct {
	streamBatchedFrames   int
	streamWireMsgs        int
	datagramBatchedFrames int
	datagramWirePayloads  int
}

type eventualStateFrameKey struct {
	id     int64
	mask   uint64
	full   bool
	public bool
}

type eventualStateTickCache struct {
	frames map[eventualStateFrameKey]eventualStateFrame
}

type eventualStateSendScratch struct {
	dirtyChanges   []eventualStateChange
	pendingChanges []eventualStateChange
	streamChanges  []eventualStateChange
	streamFrames   [][]byte
	payload        []byte
}

func newEventualStateTickCache() *eventualStateTickCache {
	return &eventualStateTickCache{
		frames: make(map[eventualStateFrameKey]eventualStateFrame),
	}
}

func newEventualStateTracker() *eventualStateTracker {
	return &eventualStateTracker{}
}

func (t *eventualStateTracker) markDirty(ids []int64) {
	for _, id := range ids {
		t.markDirtyFull(id)
	}
}

func (t *eventualStateTracker) markDirtyMask(id int64, mask uint64) {
	t.markDirtyChange(eventualStateChange{id: id, mask: mask})
}

func (t *eventualStateTracker) markDirtyFull(id int64) {
	t.markDirtyChange(eventualStateChange{id: id, full: true})
}

func mergeEventualChange(existing, incoming eventualStateChange) eventualStateChange {
	// Public is sticky until a full ownership refresh explicitly clears the tracker.
	existing.public = existing.public || incoming.public
	if existing.full || incoming.full {
		existing.full = true
		existing.mask = 0
	} else {
		existing.mask |= incoming.mask
	}
	return existing
}

func (t *eventualStateTracker) markDirtyChange(ch eventualStateChange) {
	if ch.id == 0 || (!ch.full && ch.mask == 0) {
		return
	}
	if existing, ok := t.dirtySet[ch.id]; ok {
		t.dirtySet[ch.id] = mergeEventualChange(existing, ch)
		return
	}
	if len(t.dirtyQueue) != len(t.dirtySet) {
		t.compactDirtyQueueNow()
	}
	if t.dirtySet == nil {
		t.dirtySet = make(map[int64]eventualStateChange)
	}
	t.dirtySet[ch.id] = ch
	t.dirtyQueue = append(t.dirtyQueue, ch.id)
}

func (t *eventualStateTracker) dirtyIDs() []int64 {
	return t.dirtyIDsInto(nil)
}

func (t *eventualStateTracker) dirtyIDsInto(ids []int64) []int64 {
	ids = ids[:0]
	if len(t.dirtySet) == 0 {
		return ids
	}
	if len(t.dirtyQueue) == len(t.dirtySet) {
		for _, id := range t.dirtyQueue {
			ids = append(ids, id)
		}
		return ids
	}
	for _, id := range t.dirtyQueue {
		if _, ok := t.dirtySet[id]; ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func (t *eventualStateTracker) dirtyChangesInto(changes []eventualStateChange) []eventualStateChange {
	changes = changes[:0]
	if len(t.dirtySet) == 0 {
		return changes
	}
	for _, id := range t.dirtyQueue {
		if ch, ok := t.dirtySet[id]; ok {
			changes = append(changes, ch)
		}
	}
	return changes
}

// hasDirty reports whether the tracker has unsent or requeued dirty state.
func (t *eventualStateTracker) hasDirty() bool {
	return len(t.dirtySet) != 0
}

// A healthy session typically has just a few packets awaiting feedback.
// Index larger windows to bound the work of out-of-order ACKs on slow links.
func (t *eventualStateTracker) flightPosition(token uint64) int {
	if t.flightIndex != nil {
		if i, ok := t.flightIndex[token]; ok {
			return i
		}
		return -1
	}
	for i := range t.inFlight {
		if t.inFlight[i].token == token {
			return i
		}
	}
	return -1
}

func (t *eventualStateTracker) takeFlight(i int) []eventualStateChange {
	last := len(t.inFlight) - 1
	f := t.inFlight[i]
	t.inFlight[i] = t.inFlight[last]
	t.inFlight[last] = eventualFlight{}
	t.inFlight = t.inFlight[:last]
	if t.flightIndex != nil {
		delete(t.flightIndex, f.token)
		if i < last {
			t.flightIndex[t.inFlight[i].token] = i
		}
	}
	return f.changes
}

func (t *eventualStateTracker) markSent(token uint64, changes []eventualStateChange) {
	if len(changes) == 0 {
		return
	}
	if i := t.flightPosition(token); i >= 0 {
		t.releaseInFlightChanges(t.takeFlight(i))
	}
	cp := t.borrowInFlightChanges(len(changes))
	cp = append(cp, changes...)
	if t.flightIndex == nil && len(t.inFlight) == 8 {
		t.flightIndex = make(map[uint64]int, 16)
		for i, f := range t.inFlight {
			t.flightIndex[f.token] = i
		}
	}
	if t.flightIndex != nil {
		t.flightIndex[token] = len(t.inFlight)
	}
	t.inFlight = append(t.inFlight, eventualFlight{token: token, changes: cp})
	for _, ch := range changes {
		t.inFlightBits[(ch.id>>6)&3] |= 1 << (ch.id & 63)
		if len(t.dirtySet) != 0 {
			t.clearDirty(ch.id)
		}
	}
}

func (t *eventualStateTracker) borrowInFlightChanges(n int) []eventualStateChange {
	for i := len(t.inFlightFree) - 1; i >= 0; i-- {
		buf := t.inFlightFree[i]
		if cap(buf) < n {
			continue
		}
		last := len(t.inFlightFree) - 1
		t.inFlightFree[i] = t.inFlightFree[last]
		t.inFlightFree[last] = nil
		t.inFlightFree = t.inFlightFree[:last]
		return buf[:0]
	}
	// Leave room for visibility changes between ACKs. Exact-fit slices
	// accumulate one free buffer per successively larger batch.
	return make([]eventualStateChange, 0, max(16, n))
}

func (t *eventualStateTracker) releaseInFlightChanges(changes []eventualStateChange) {
	if cap(changes) == 0 || cap(changes) > eventualInFlightFreeMaxCap || len(t.inFlightFree) >= eventualInFlightFreeLimit {
		return
	}
	t.inFlightFree = append(t.inFlightFree, changes[:0])
}

func (t *eventualStateTracker) clearDirty(id int64) {
	delete(t.dirtySet, id)
}

func (t *eventualStateTracker) clearEntity(id int64) {
	t.clearDirty(id)
	delete(t.gated, id)
	if !t.mayHaveInFlight(id) {
		return
	}
	t.inFlightBits = [4]uint64{}
	// takeFlight swaps in the last element, already filtered in this pass.
	for i := len(t.inFlight) - 1; i >= 0; i-- {
		changes := t.inFlight[i].changes
		dst := changes[:0]
		for _, ch := range changes {
			if ch.id != id {
				t.inFlightBits[(ch.id>>6)&3] |= 1 << (ch.id & 63)
				dst = append(dst, ch)
			}
		}
		if len(dst) == 0 {
			t.releaseInFlightChanges(t.takeFlight(i))
			continue
		}
		t.inFlight[i].changes = dst
	}
}

// markGated records a change delivered on the stream while datagrams are held
// back for a space transition.
func (t *eventualStateTracker) markGated(ch eventualStateChange) {
	if ch.id == 0 || (!ch.full && ch.mask == 0) {
		return
	}
	if t.gated == nil {
		t.gated = make(map[int64]eventualStateChange)
	}
	if existing, ok := t.gated[ch.id]; ok {
		ch = mergeEventualChange(existing, ch)
	}
	t.gated[ch.id] = ch
}

// releaseGated marks every change sent on the stream while gated dirty again,
// so the next datagrams carry those fields' current values even if they
// overtake the stream deltas.
func (t *eventualStateTracker) releaseGated(isLive func(int64) bool) {
	for id, ch := range t.gated {
		if isLive == nil || isLive(id) {
			t.markDirtyChange(ch)
		}
	}
	t.gated = nil
}

func (t *eventualStateTracker) clearEntities(ids []int64) {
	for _, id := range ids {
		t.clearEntity(id)
	}
}

func (t *eventualStateTracker) compactDirtyQueue() {
	if len(t.dirtyQueue) == 0 || len(t.dirtyQueue) == len(t.dirtySet) {
		return
	}
	if len(t.dirtySet) == 0 {
		t.dirtyQueue = t.dirtyQueue[:0]
		return
	}
	if len(t.dirtyQueue) <= len(t.dirtySet)*2+32 {
		return
	}
	t.compactDirtyQueueNow()
}

func (t *eventualStateTracker) compactDirtyQueueNow() {
	if len(t.dirtyQueue) == 0 || len(t.dirtyQueue) == len(t.dirtySet) {
		return
	}
	if len(t.dirtySet) == 0 {
		t.dirtyQueue = t.dirtyQueue[:0]
		return
	}
	t.dirtyQueue = t.dirtyIDsInto(t.dirtyQueue[:0])
}

func (t *eventualStateTracker) applyFeedback(feedback []golemnet.EventualStateDelivery, isLive func(int64) bool) {
	for _, f := range feedback {
		i := t.flightPosition(f.Token)
		if i < 0 {
			continue
		}
		ids := t.takeFlight(i)
		if f.Delivered {
			t.releaseInFlightChanges(ids)
			continue
		}
		t.compactDirtyQueueNow()
		for _, ch := range ids {
			if isLive != nil && !isLive(ch.id) {
				continue
			}
			if remaining := t.subtractNewerInFlight(f.Token, ch); remaining.id != 0 {
				t.markDirtyChange(remaining)
			}
		}
		t.releaseInFlightChanges(ids)
	}
}

func (t *eventualStateTracker) subtractNewerInFlight(lostToken uint64, ch eventualStateChange) eventualStateChange {
	if ch.full {
		for _, f := range t.inFlight {
			if f.token <= lostToken {
				continue
			}
			for _, newer := range f.changes {
				if newer.id == ch.id && newer.full {
					return eventualStateChange{}
				}
			}
		}
		return ch
	}

	mask := ch.mask
	for _, f := range t.inFlight {
		if f.token <= lostToken {
			continue
		}
		for _, newer := range f.changes {
			if newer.id != ch.id {
				continue
			}
			if newer.full {
				mask = 0
				break
			}
			mask &^= newer.mask
		}
		if mask == 0 {
			return eventualStateChange{}
		}
	}
	return eventualStateChange{id: ch.id, mask: mask, public: ch.public}
}

func (s *Server) eventualTracker(sessionID int64) *eventualStateTracker {
	if s.eventualTrackers == nil {
		s.eventualTrackers = make(map[int64]*eventualStateTracker)
	}
	t := s.eventualTrackers[sessionID]
	if t == nil {
		t = newEventualStateTracker()
		s.eventualTrackers[sessionID] = t
	}
	return t
}

func (s *Server) applyEventualStateFeedback(sessionID int64, feedback []golemnet.EventualStateDelivery) {
	if len(feedback) == 0 || s.eventualTrackers == nil {
		return
	}
	if t := s.eventualTrackers[sessionID]; t != nil {
		t.applyFeedback(feedback, func(id int64) bool {
			_, ok := s.reg.Get(id)
			return ok
		})
	}
}

func (s *Server) nextEventualStateToken() uint64 {
	s.nextEventualToken++
	return s.nextEventualToken
}

// eventualChangeForDelta returns the eventual replication change represented by
// the most recent registry delta for id.
func (s *Server) eventualChangeForDelta(id int64) eventualStateChange {
	e, ok := s.reg.Get(id)
	if !ok {
		return eventualStateChange{id: id, full: true}
	}
	if d, ok := e.(registry.ReplicationDeltaEntity); ok {
		if mask := d.LastFlushMask(); mask != 0 {
			return eventualStateChange{id: id, mask: mask}
		}
	}
	return eventualStateChange{id: id, full: true}
}

// clearEventualEntity drops pending eventual state for one session/entity pair.
func (s *Server) clearEventualEntity(sessionID, entityID int64) {
	if s.eventualTrackers == nil {
		return
	}
	if t := s.eventualTrackers[sessionID]; t != nil {
		t.clearEntity(entityID)
	}
}

func (t *eventualStateTracker) mayHaveInFlight(id int64) bool {
	return t.inFlightBits[(id>>6)&3]&(1<<(id&63)) != 0
}

// clearEventualEntities drops pending eventual state for removed entities.
func (s *Server) clearEventualEntities(entityIDs []int64) {
	if len(entityIDs) == 0 || s.eventualTrackers == nil {
		return
	}
	for _, t := range s.eventualTrackers {
		hasPending := t.hasDirty() || len(t.gated) > 0
		for _, id := range entityIDs {
			if !t.mayHaveInFlight(id) && !hasPending {
				continue
			}
			t.clearEntity(id)
		}
	}
}

func (c *eventualStateTickCache) frame(s *Server, ch eventualStateChange) (eventualStateFrame, bool, error) {
	key := eventualStateFrameKey{id: ch.id, mask: ch.mask, full: ch.full, public: ch.public}
	if f, ok := c.frames[key]; ok {
		return f, true, nil
	}
	f, live, err := s.eventualFrameForChange(ch)
	if err != nil || !live {
		return f, live, err
	}
	c.frames[key] = f
	return f, true, nil
}

// eventualPreparedFrameForChange builds a reusable current-tick frame for ch.
func (s *Server) eventualPreparedFrameForChange(ch eventualStateChange) (eventualPreparedFrame, error) {
	f, live, err := s.eventualFrameForChange(ch)
	if err != nil {
		return eventualPreparedFrame{}, err
	}
	return eventualPreparedFrame{change: ch, frame: f, live: live}, nil
}

// eventualFrameForChange serializes the current entity values represented by ch.
// When ch.public is set, owner-only fields are omitted / masked out so cache
// keys cannot reuse private bytes for public recipients. Defense in depth:
// public deltas always reapply PublicReplicationMask immediately before
// compact/stream serialization so a stale private bit left in a merged retry
// mask cannot leak after ownership transfer.
func (s *Server) eventualFrameForChange(ch eventualStateChange) (eventualStateFrame, bool, error) {
	e, ok := s.reg.Get(ch.id)
	if !ok {
		return eventualStateFrame{}, false, nil
	}
	f, live, err := s.eventualFrameForEntity(e, ch)
	f.ownerScoped = entityIsOwnerScoped(e)
	return f, live, err
}

func (s *Server) eventualFrameForEntity(e Entity, ch eventualStateChange) (eventualStateFrame, bool, error) {
	if ch.full {
		if ch.public && !entityIsOwnerScoped(e) {
			return eventualStateFrame{}, true, fmt.Errorf("public full for eventual entity %d: missing OwnerScopedEntity", ch.id)
		}
		data, err := fullUpdateForView(e, recipientView(ch.public))
		if err != nil {
			return eventualStateFrame{}, true, fmt.Errorf("full update for eventual entity %d: %w", ch.id, err)
		}
		f := eventualStateFrame{stream: s.listener.Wrap(data)}
		return f, true, nil
	}

	mask := ch.mask
	if ch.public {
		scoped, ok := e.(registry.OwnerScopedEntity)
		if !ok {
			return eventualStateFrame{}, true, fmt.Errorf("public delta for eventual entity %d: missing OwnerScopedEntity", ch.id)
		}
		mask = scoped.PublicReplicationMask(mask)
		if mask == 0 {
			// Live entity, but nothing public remains — clear dirty safely.
			return eventualStateFrame{}, true, nil
		}
	}

	compact, err := s.compactDeltaForMask(ch.id, mask)
	if err != nil {
		return eventualStateFrame{}, true, err
	}
	if compact != nil {
		payloadLen := golemnet.CompactStateDatagramFramePayloadLen(compact)
		if payloadLen <= golemnet.EventualStateDatagramPayloadBudget() {
			f := eventualStateFrame{
				datagram:     compact,
				payloadLen:   payloadLen,
				fitsDatagram: true,
			}
			return f, true, nil
		}
	}

	var data []byte
	if delta, ok := e.(registry.ReplicationDeltaEntity); ok {
		data, err = delta.MarshalDeltaMask(mask)
		if err != nil {
			return eventualStateFrame{}, true, fmt.Errorf("delta update for eventual entity %d: %w", ch.id, err)
		}
		if data == nil {
			return eventualStateFrame{}, true, nil
		}
	} else {
		data, err = fullUpdateForView(e, recipientView(ch.public))
		if err != nil {
			return eventualStateFrame{}, true, fmt.Errorf("full update for eventual entity %d: %w", ch.id, err)
		}
	}

	f := eventualStateFrame{stream: s.listener.Wrap(data)}
	return f, true, nil
}

func (s *Server) sendEventualState(sessionID int64, t *eventualStateTracker, cache *eventualStateTickCache) (eventualStateSendStats, error) {
	scratch := &s.eventualScratch
	changes := t.dirtyChangesInto(scratch.dirtyChanges)
	scratch.dirtyChanges = changes
	if len(changes) == 0 {
		t.compactDirtyQueue()
		scratch.dirtyChanges = changes[:0]
		return eventualStateSendStats{}, nil
	}
	stats, err := s.sendEventualStateChanges(sessionID, t, cache, changes)
	t.compactDirtyQueue()
	scratch.dirtyChanges = changes[:0]
	return stats, err
}

// sendEventualStateChanges sends an already-collected set of eventual state
// changes and records datagram sends in the tracker for feedback handling.
func (s *Server) sendEventualStateChanges(sessionID int64, t *eventualStateTracker, cache *eventualStateTickCache, changes []eventualStateChange) (eventualStateSendStats, error) {
	if len(changes) == 0 {
		return eventualStateSendStats{}, nil
	}
	if cache == nil {
		cache = newEventualStateTickCache()
	}
	return s.sendEventualFrames(sessionID, t, changes, cache, nil)
}

// sendPreparedEventualStateFrames sends prebuilt eventual frames for one session.
func (s *Server) sendPreparedEventualStateFrames(sessionID int64, t *eventualStateTracker, prepared []eventualPreparedFrame) (eventualStateSendStats, error) {
	return s.sendEventualFrames(sessionID, t, nil, nil, prepared)
}

// sendEventualFrames owns packing and submission for either cached changes or
// prepared frames. The two adapters supply mutually exclusive slices. Reading
// them directly avoids per-frame callback/struct-copy overhead and an extra slice.
// A private frame of an owner-scoped entity is re-checked against the
// session's current ownership after it was built (publicEventualFrame).
func (s *Server) sendEventualFrames(sessionID int64, t *eventualStateTracker, changes []eventualStateChange, cache *eventualStateTickCache, prepared []eventualPreparedFrame) (eventualStateSendStats, error) {
	count := len(changes)
	if prepared != nil {
		count = len(prepared)
	}
	if count == 0 {
		return eventualStateSendStats{}, nil
	}

	var (
		scratch        = &s.eventualScratch
		streamFrames   = scratch.streamFrames[:0]
		streamChanges  = scratch.streamChanges[:0]
		pendingChanges = scratch.pendingChanges[:0]
		payload        = scratch.payload[:0]
		pendingBytes   int
		stats          eventualStateSendStats
	)
	defer func() {
		clear(streamFrames)
		scratch.pendingChanges = pendingChanges[:0]
		scratch.streamChanges = streamChanges[:0]
		scratch.streamFrames = streamFrames[:0]
		scratch.payload = payload[:0]
	}()

	flushPending := func() (bool, error) {
		if len(pendingChanges) == 0 {
			return false, nil
		}
		token := s.nextEventualStateToken()
		if err := s.listener.SendEventualState(sessionID, token, payload); err != nil {
			if isDisconnectedSessionSend(err) {
				return true, nil
			}
			return false, err
		}
		t.markSent(token, pendingChanges)
		stats.datagramBatchedFrames += len(pendingChanges)
		stats.datagramWirePayloads++
		pendingChanges = pendingChanges[:0]
		payload = payload[:0]
		pendingBytes = 0
		return false, nil
	}

	for i := 0; i < count; i++ {
		var ch eventualStateChange
		var frame eventualStateFrame
		var live bool
		if prepared != nil {
			ch, frame, live = prepared[i].change, prepared[i].frame, prepared[i].live
		} else {
			ch = changes[i]
			var err error
			frame, live, err = cache.frame(s, ch)
			if err != nil {
				return stats, err
			}
		}
		if live && frame.ownerScoped && !ch.public && !s.sessionOwnsEntity(sessionID, ch.id) {
			var err error
			ch, frame, live, err = s.publicEventualFrame(ch, cache)
			if err != nil {
				return stats, err
			}
		}
		if !live {
			t.clearDirty(ch.id)
			continue
		}
		if frame.datagram == nil && frame.stream == nil {
			t.clearDirty(ch.id)
			continue
		}
		if !frame.fitsDatagram {
			streamFrames = append(streamFrames, frame.stream)
			streamChanges = append(streamChanges, ch)
			continue
		}
		if pendingBytes > 0 && pendingBytes+frame.payloadLen > golemnet.EventualStateDatagramPayloadBudget() {
			sessionGone, err := flushPending()
			if err != nil || sessionGone {
				return stats, err
			}
		}
		pendingChanges = append(pendingChanges, ch)
		payload = golemnet.AppendCompactStateDatagramFrame(payload, frame.datagram)
		pendingBytes += frame.payloadLen
	}
	sessionGone, err := flushPending()
	if err != nil || sessionGone {
		return stats, err
	}
	if len(streamFrames) > 0 {
		transport, connected := s.listener.SessionTransport(sessionID)
		if !connected {
			return stats, nil
		}
		sent, err := s.sendReplicationStream(sessionID, transport, streamFrames, countBeforeSend)
		if err != nil {
			if isDisconnectedSessionSend(err) {
				return stats, nil
			}
			return stats, err
		}
		stats.add(sent)
		for _, ch := range streamChanges {
			t.clearDirty(ch.id)
		}
	}
	return stats, nil
}

// publicEventualFrame replaces a private eventual change whose recipient lost
// ownership after its view was chosen (eventualChangeForSession) with the
// public change and its frame. Server.SetOwner changes the registry owner
// before it bumps the state revision, so private bytes stamped with the bumped
// revision always fail the caller's ownership re-check. The public change is
// what markSent records, so a retry after datagram loss stays public. cache may
// be nil (prepared frames).
func (s *Server) publicEventualFrame(ch eventualStateChange, cache *eventualStateTickCache) (eventualStateChange, eventualStateFrame, bool, error) {
	pub := eventualStateChange{id: ch.id, full: ch.full, public: true}
	if !ch.full {
		e, ok := s.reg.Get(ch.id)
		if !ok {
			return pub, eventualStateFrame{}, false, nil
		}
		pub.mask = e.(registry.OwnerScopedEntity).PublicReplicationMask(ch.mask)
		if pub.mask == 0 {
			// Nothing public changed: the caller drops the change.
			return pub, eventualStateFrame{}, true, nil
		}
	}
	if cache != nil {
		f, live, err := cache.frame(s, pub)
		return pub, f, live, err
	}
	f, live, err := s.eventualFrameForChange(pub)
	return pub, f, live, err
}
