package golem

import (
	"fmt"
	"sync"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

type eventualStateChange struct {
	id     int64
	mask   uint64
	full   bool
	public bool // true = serialize public/redacted payload for non-owners
	retry  bool // contains fields requeued after a lost replica record
	stream bool // keep this change ordered behind a reliable refresh
}

type eventualInFlightEntry struct {
	token uint64
	start int32
	count int32
}

const eventualRemovedPruneThreshold = 256

type eventualStateTracker struct {
	// Keep the steady-state hot fields in the first 64-byte cache line:
	// dirtySet stays nil until loss/gating occurs so hasDirty() checks a single
	// word without chasing an empty map header. inFlightInline holds the common
	// 1..4 in-flight tokens directly beside it to avoid a second heap pointer chase.
	dirtySet       map[int64]eventualStateChange
	inFlight       []eventualInFlightEntry
	inFlightHead   int
	inFlightBuf    []eventualStateChange
	inFlightInline [4]eventualInFlightEntry
	inFlightGaps   bool // retired or shortened records leave space until compaction

	dirtyQueue []int64
	// gated merges changes sent on the stream while a space transition awaits
	// SpaceAck; releaseGated turns them into dirty state. Nil when unused.
	gated map[int64]eventualStateChange

	refreshes                     map[int64]streamRefresh
	receiptNeeded, receiptPending bool
	frozenRetries                 bool // snapshot for this pass, only while dirty
	receiptTransition             uint64

	// srv and sid register this tracker in Server.eventualDirtyTrackers only
	// while dirtySet or gated is non-empty, keeping global removal clears O(1).
	srv *Server
	sid int64
}

type eventualStateFrame struct {
	datagram     []byte
	stream       []byte
	payloadLen   int
	fitsDatagram bool
	age          uint16
	// ownerScoped marks frames of OwnerScopedEntity entities, whose private
	// bytes are re-checked against the recipient's ownership before sending.
	ownerScoped bool
	replica     replicaReason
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
	stream bool
}

type eventualStateTickCache struct {
	frames map[eventualStateFrameKey]eventualStateFrame
	// compactBuf holds compact delta bytes encoded into the cache during one
	// tick so retry/fallback paths reuse memory without per-frame allocations.
	compactBuf []byte
}

func (c *eventualStateTickCache) reset() {
	if c.frames == nil {
		c.frames = make(map[eventualStateFrameKey]eventualStateFrame)
	} else if len(c.frames) > 0 {
		clear(c.frames)
	}
	if cap(c.compactBuf) > tickSlabMaxPoolCap {
		c.compactBuf = nil
	} else {
		c.compactBuf = c.compactBuf[:0]
	}
}

type eventualStateSendScratch struct {
	retiredReplicas []int64
	outstanding     *outstandingMaskIndex
	dirtyChanges    []eventualStateChange
	pendingChanges  []eventualStateChange
	streamChanges   []eventualStateChange
	streamFrames    [][]byte
}

// One tick-owned index per Server. Use the low ID bits for locality, but
// always compare the entire ID. Collisions spill to an exact, reusable map.
type outstandingMaskIndex struct {
	slots      [512]outstandingMaskSlot
	removed    [2048]uint64
	generation uint64
	overflow   map[int64]uint64
}

type outstandingMaskSlot struct {
	id         int64
	mask       uint64
	generation uint64
}

func (m *outstandingMaskIndex) slot(id int64) *outstandingMaskSlot {
	return &m.slots[uint64(id)%uint64(len(m.slots))]
}

func (m *outstandingMaskIndex) mask(id int64) uint64 {
	if m == nil {
		return 0
	}
	slot := m.slot(id)
	if slot.generation != m.generation {
		return 0
	}
	if slot.id == id {
		return slot.mask
	}
	return m.overflow[id]
}

// Each bucket retains an upper bound on the retirement tokens of all its
// IDs. Pruning can leave this high, which only costs an extra exact lookup.
func (m *outstandingMaskIndex) retire(id int64, token uint64) {
	i := uint64(id) % uint64(len(m.removed))
	m.removed[i] = max(m.removed[i], token)
}

// ACKs describe receipt, not the order in which the client applied revisions.
// If two packets arrive in reverse order, both may be acknowledged even
// though the earlier one was discarded. Include its fields in the newer
// record. Build this index only when transmissions overlap, reusing one
// scratch index across sessions and leaving the ordinary FIFO ACK path alone.
func (s *Server) outstandingMasks(t *eventualStateTracker) *outstandingMaskIndex {
	if t.inFlightCount() == 0 {
		return nil
	}
	masks := s.eventualScratch.outstanding
	if masks == nil {
		masks = new(outstandingMaskIndex)
		s.eventualScratch.outstanding = masks
		for id, token := range s.eventualRemoved {
			masks.retire(id, token)
		}
	}
	masks.generation++
	if masks.generation == 0 {
		clear(masks.slots[:])
		masks.generation = 1
	}
	clear(masks.overflow)
	for _, entry := range t.inFlight[t.inFlightHead:] {
		changes := t.inFlightBuf[entry.start : entry.start+entry.count]
		for i := range changes {
			ch := &changes[i]
			removed := masks.removed[uint64(ch.id)%uint64(len(masks.removed))]
			if entry.token <= removed && len(s.eventualRemoved) != 0 && entry.token <= s.eventualRemoved[ch.id] {
				continue
			}
			slot := masks.slot(ch.id)
			if slot.generation != masks.generation {
				slot.id, slot.mask, slot.generation = ch.id, ch.mask, masks.generation
			} else if slot.id == ch.id {
				slot.mask |= ch.mask
			} else {
				if masks.overflow == nil {
					masks.overflow = make(map[int64]uint64)
				}
				masks.overflow[ch.id] |= ch.mask
			}
		}
	}
	return masks
}

// Handoffs and the inbox can both replace projections before the next
// feedback drain. Collect their fences so pruning scans the trackers once.
func (s *Server) retireReplicaFeedback(id int64) {
	if len(s.eventualTrackers) != 0 {
		s.eventualScratch.retiredReplicas = append(s.eventualScratch.retiredReplicas, id)
	}
}

// eventualPayloadBuf is a pooled datagram payload buffer implementing
// golemnet.Releaser so fallback/broadcast/multi-space datagram sends recycle
// buffers once writePump copies them into packetScratch.
type eventualPayloadBuf struct {
	buf   []byte
	frame [1]golemnet.SlabFrame
}

var eventualPayloadPool = sync.Pool{
	New: func() any {
		return &eventualPayloadBuf{
			buf: make([]byte, 0, golemnet.EventualStateDatagramPayloadBudget()),
		}
	},
}

func acquireEventualPayloadBuf() *eventualPayloadBuf {
	b := eventualPayloadPool.Get().(*eventualPayloadBuf)
	b.buf = b.buf[:0]
	return b
}

func (b *eventualPayloadBuf) Release() {
	if cap(b.buf) <= golemnet.EventualStateDatagramPayloadBudget()*2 {
		b.buf = b.buf[:0]
		eventualPayloadPool.Put(b)
	}
}

func newEventualStateTickCache() *eventualStateTickCache {
	return &eventualStateTickCache{
		frames: make(map[eventualStateFrameKey]eventualStateFrame),
	}
}

func newEventualStateTracker() *eventualStateTracker {
	t := &eventualStateTracker{
		inFlightBuf: make([]eventualStateChange, 0, 32),
	}
	t.inFlight = t.inFlightInline[:0]
	return t
}

func (t *eventualStateTracker) syncDirtyRegistration() {
	if t.srv == nil {
		return
	}
	if len(t.dirtySet) > 0 || len(t.gated) > 0 {
		if t.srv.eventualDirtyTrackers == nil {
			t.srv.eventualDirtyTrackers = make(map[int64]*eventualStateTracker)
		}
		t.srv.eventualDirtyTrackers[t.sid] = t
	} else if t.srv.eventualDirtyTrackers != nil {
		delete(t.srv.eventualDirtyTrackers, t.sid)
	}
}

func (t *eventualStateTracker) inFlightCount() int {
	return len(t.inFlight) - t.inFlightHead
}

func (t *eventualStateTracker) inFlightChangesForToken(token uint64) ([]eventualStateChange, bool) {
	for i := t.inFlightHead; i < len(t.inFlight); i++ {
		if t.inFlight[i].token == token {
			e := t.inFlight[i]
			return t.inFlightBuf[e.start : e.start+e.count], true
		}
	}
	return nil, false
}

func (t *eventualStateTracker) minInFlightToken() (uint64, bool) {
	if t.inFlightHead < len(t.inFlight) {
		return t.inFlight[t.inFlightHead].token, true
	}
	return 0, false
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
	existing.retry = existing.retry || incoming.retry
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
	wasEmpty := len(t.dirtySet) == 0 && len(t.gated) == 0
	if t.dirtySet == nil {
		t.dirtySet = make(map[int64]eventualStateChange)
	}
	if existing, ok := t.dirtySet[ch.id]; ok {
		t.dirtySet[ch.id] = mergeEventualChange(existing, ch)
		return
	}
	if len(t.dirtyQueue) != len(t.dirtySet) {
		t.compactDirtyQueueNow()
	}
	t.dirtySet[ch.id] = ch
	t.dirtyQueue = append(t.dirtyQueue, ch.id)
	if wasEmpty {
		t.syncDirtyRegistration()
	}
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

func (t *eventualStateTracker) resetInFlight() {
	t.inFlight = t.inFlight[:0]
	t.inFlightHead = 0
	t.inFlightBuf = t.inFlightBuf[:0]
	t.inFlightGaps = false
}

func (t *eventualStateTracker) markSent(token uint64, changes []eventualStateChange) {
	if len(changes) == 0 {
		return
	}
	if len(t.refreshes) != 0 {
		for _, ch := range changes {
			delete(t.refreshes, ch.id)
		}
	}

	// Handle rare overwrite of an existing token (synthetic tests).
	if len(t.inFlight) > t.inFlightHead && t.inFlight[len(t.inFlight)-1].token >= token {
		for i := len(t.inFlight) - 1; i >= t.inFlightHead; i-- {
			if t.inFlight[i].token == token {
				copy(t.inFlight[i:], t.inFlight[i+1:])
				t.inFlight = t.inFlight[:len(t.inFlight)-1]
				t.inFlightGaps = true
				break
			}
			if t.inFlight[i].token < token {
				break
			}
		}
	}

	if t.inFlightHead == len(t.inFlight) {
		t.resetInFlight()
	} else if (cap(t.inFlightBuf)-len(t.inFlightBuf) < len(changes) && t.inFlightGaps) ||
		(len(t.inFlight) == cap(t.inFlight) && t.inFlightHead > 0) {
		t.compactInFlight()
	}
	start := int32(len(t.inFlightBuf))
	t.inFlightBuf = append(t.inFlightBuf, changes...)
	entry := eventualInFlightEntry{token: token, start: start, count: int32(len(changes))}
	if len(t.inFlight) == t.inFlightHead || t.inFlight[len(t.inFlight)-1].token < token {
		t.inFlight = append(t.inFlight, entry)
	} else {
		idx := len(t.inFlight)
		for idx > t.inFlightHead && t.inFlight[idx-1].token > token {
			idx--
		}
		t.inFlight = append(t.inFlight, eventualInFlightEntry{})
		copy(t.inFlight[idx+1:], t.inFlight[idx:])
		t.inFlight[idx] = entry
	}
	if len(t.dirtySet) > 0 {
		for _, ch := range changes {
			delete(t.dirtySet, ch.id)
		}
		if len(t.dirtySet) == 0 {
			t.syncDirtyRegistration()
		}
	}
}

func (t *eventualStateTracker) compactInFlight() {
	if t.inFlightHead == len(t.inFlight) {
		t.resetInFlight()
		return
	}
	t.inFlightGaps = false
	active := t.inFlight[t.inFlightHead:]
	ordered := true
	prevEnd := int32(0)
	for _, e := range active {
		if e.start < prevEnd {
			ordered = false
			break
		}
		prevEnd = e.start + e.count
	}
	if ordered {
		w := int32(0)
		for i, e := range active {
			if e.start != w {
				copy(t.inFlightBuf[w:], t.inFlightBuf[e.start:e.start+e.count])
			}
			t.inFlight[i] = eventualInFlightEntry{token: e.token, start: w, count: e.count}
			w += e.count
		}
		t.inFlight = t.inFlight[:len(active)]
		t.inFlightHead = 0
		t.inFlightBuf = t.inFlightBuf[:w]
		return
	}
	total := int32(0)
	for _, e := range active {
		total += e.count
	}
	fresh := make([]eventualStateChange, 0, total)
	for i, e := range active {
		start := int32(len(fresh))
		fresh = append(fresh, t.inFlightBuf[e.start:e.start+e.count]...)
		t.inFlight[i] = eventualInFlightEntry{token: e.token, start: start, count: e.count}
	}
	t.inFlight = t.inFlight[:len(active)]
	t.inFlightHead = 0
	t.inFlightBuf = fresh
}

func (t *eventualStateTracker) clearDirty(id int64) {
	if len(t.dirtySet) == 0 {
		return
	}
	delete(t.dirtySet, id)
	if len(t.dirtySet) == 0 {
		t.syncDirtyRegistration()
	}
}

func (t *eventualStateTracker) clearDirtyAndGated(id int64) {
	changed := false
	if len(t.dirtySet) > 0 {
		delete(t.dirtySet, id)
		changed = true
	}
	if len(t.gated) > 0 {
		delete(t.gated, id)
		changed = true
	}
	if changed && len(t.dirtySet) == 0 && len(t.gated) == 0 {
		t.syncDirtyRegistration()
	}
}

func (t *eventualStateTracker) clearEntity(id int64) {
	delete(t.refreshes, id)
	t.clearDirtyAndGated(id)
	if t.inFlightHead == len(t.inFlight) {
		return
	}
	w := t.inFlightHead
	for i := t.inFlightHead; i < len(t.inFlight); i++ {
		e := t.inFlight[i]
		changes := t.inFlightBuf[e.start : e.start+e.count]
		dst := changes[:0]
		for _, ch := range changes {
			if ch.id != id {
				dst = append(dst, ch)
			}
		}
		if len(dst) < len(changes) {
			t.inFlightGaps = true
		}
		if len(dst) == 0 {
			continue
		}
		e.count = int32(len(dst))
		t.inFlight[w] = e
		w++
	}
	t.inFlight = t.inFlight[:w]
	if t.inFlightHead == len(t.inFlight) {
		t.resetInFlight()
	}
}

// markGated records a change delivered on the stream while datagrams are held
// back for a space transition.
func (t *eventualStateTracker) markGated(ch eventualStateChange) {
	if ch.id == 0 || (!ch.full && ch.mask == 0) {
		return
	}
	wasEmpty := len(t.dirtySet) == 0 && len(t.gated) == 0
	if t.gated == nil {
		t.gated = make(map[int64]eventualStateChange)
	}
	if existing, ok := t.gated[ch.id]; ok {
		ch = mergeEventualChange(existing, ch)
	}
	t.gated[ch.id] = ch
	if wasEmpty {
		t.syncDirtyRegistration()
	}
}

// releaseGated marks every change sent on the stream while gated dirty again,
// so the next datagrams carry those fields' current values even if they
// overtake the stream deltas.
func (t *eventualStateTracker) releaseGated(isLive func(int64) bool) {
	if len(t.gated) == 0 {
		t.gated = nil
		return
	}
	for id, ch := range t.gated {
		if isLive == nil || isLive(id) {
			t.markDirtyChange(ch)
		}
	}
	t.gated = nil
	t.syncDirtyRegistration()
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

func (t *eventualStateTracker) applySingleFeedback(f golemnet.EventualStateDelivery, reg *registry.Registry, isLive func(int64) bool, removed map[int64]uint64) {
	n := len(t.inFlight)
	if t.inFlightHead >= n {
		return
	}
	// Fast path: ACKs arrive in FIFO token order.
	head := t.inFlight[t.inFlightHead]
	if head.token == f.Token {
		t.inFlightHead++
		if !f.Delivered {
			t.requeueLostChanges(f.Token, t.inFlightBuf[head.start:head.start+head.count], reg, isLive, removed)
		}
		if t.inFlightHead == n {
			t.resetInFlight()
		} else {
			t.inFlightGaps = true
		}
		return
	}

	// Out-of-order ACK/loss: locate token in the active sorted slice.
	idx := -1
	activeLen := n - t.inFlightHead
	if activeLen <= 8 {
		for i := t.inFlightHead + 1; i < n; i++ {
			if t.inFlight[i].token == f.Token {
				idx = i
				break
			}
			if t.inFlight[i].token > f.Token {
				return
			}
		}
	} else {
		lo, hi := t.inFlightHead+1, n
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			tok := t.inFlight[mid].token
			if tok == f.Token {
				idx = mid
				break
			}
			if tok < f.Token {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
	}
	if idx < 0 {
		return
	}
	entry := t.inFlight[idx]
	copy(t.inFlight[idx:], t.inFlight[idx+1:])
	t.inFlight = t.inFlight[:n-1]
	// The earlier head is still outstanding.
	t.inFlightGaps = true
	if !f.Delivered {
		t.requeueLostChanges(f.Token, t.inFlightBuf[entry.start:entry.start+entry.count], reg, isLive, removed)
	}
}

func (t *eventualStateTracker) requeueLostChanges(lostToken uint64, lost []eventualStateChange, reg *registry.Registry, isLive func(int64) bool, removed map[int64]uint64) {
	t.compactDirtyQueueNow()
	for _, ch := range lost {
		if removed != nil {
			if remTok, ok := removed[ch.id]; ok && lostToken <= remTok {
				continue
			}
		}
		if reg != nil {
			e, ok := reg.Get(ch.id)
			if !ok {
				continue
			}
			if r, remote := e.(*replica); remote {
				if r.revoked.Load() {
					continue
				}
				if t.srv != nil {
					t.srv.worker.replicaStats.LostRecords++
				}
				ch.retry = true
			}
		} else if isLive != nil && !isLive(ch.id) {
			continue
		}
		if remaining := t.subtractNewerInFlight(lostToken, ch); remaining.id != 0 {
			t.markDirtyChange(remaining)
		}
	}
}

func (t *eventualStateTracker) subtractNewerInFlight(lostToken uint64, ch eventualStateChange) eventualStateChange {
	if ch.full {
		for i := t.inFlightHead; i < len(t.inFlight); i++ {
			e := t.inFlight[i]
			if e.token <= lostToken {
				continue
			}
			for _, newer := range t.inFlightBuf[e.start : e.start+e.count] {
				if newer.id == ch.id && newer.full {
					return eventualStateChange{}
				}
			}
		}
		return ch
	}

	mask := ch.mask
	for i := t.inFlightHead; i < len(t.inFlight); i++ {
		e := t.inFlight[i]
		if e.token <= lostToken {
			continue
		}
		for _, newer := range t.inFlightBuf[e.start : e.start+e.count] {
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
	ch.mask = mask
	return ch
}

func (s *Server) eventualTracker(sessionID int64) *eventualStateTracker {
	if s.eventualTrackers == nil {
		s.eventualTrackers = make(map[int64]*eventualStateTracker)
	}
	t := s.eventualTrackers[sessionID]
	if t == nil {
		t = newEventualStateTracker()
		t.srv = s
		t.sid = sessionID
		s.eventualTrackers[sessionID] = t
	}
	return t
}

func (s *Server) nextEventualStateToken() uint64 {
	if s.Partitioned() {
		s.nextEventualToken = s.gateway.token.Add(1)
		return s.nextEventualToken
	}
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
	if movementSnap(e) {
		return eventualStateChange{id: id, full: true}
	}
	if r, ok := e.(*replica); ok && r.incremental {
		return eventualStateChange{id: id, mask: r.sample.mask}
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

// clearEventualEntities drops pending eventual state for removed entities in
// O(len(entityIDs) + len(eventualDirtyTrackers)) time instead of scanning every
// session's in-flight table. Lost tokens <= the recorded watermark are ignored
// lazily when loss feedback arrives.
func (s *Server) clearEventualEntities(entityIDs []int64) {
	if len(entityIDs) == 0 || len(s.eventualTrackers) == 0 {
		return
	}
	watermark := s.nextEventualToken
	if s.Partitioned() {
		watermark = s.gateway.token.Load()
	}
	if s.eventualRemoved == nil {
		s.eventualRemoved = make(map[int64]uint64, len(entityIDs))
	}
	for _, id := range entityIDs {
		s.eventualRemoved[id] = watermark
		if masks := s.eventualScratch.outstanding; masks != nil {
			masks.retire(id, watermark)
		}
	}
	if len(s.eventualDirtyTrackers) > 0 {
		for _, t := range s.eventualDirtyTrackers {
			for _, id := range entityIDs {
				t.clearDirtyAndGated(id)
			}
		}
	}
	if len(s.eventualRemoved) > eventualRemovedPruneThreshold {
		s.pruneEventualRemoved()
	}
}

func (s *Server) pruneEventualRemoved() {
	var minToken uint64
	hasInFlight := false
	for _, t := range s.eventualTrackers {
		if tok, ok := t.minInFlightToken(); ok {
			if !hasInFlight || tok < minToken {
				minToken = tok
				hasInFlight = true
			}
		}
	}
	if !hasInFlight {
		clear(s.eventualRemoved)
		return
	}
	for id, remTok := range s.eventualRemoved {
		if remTok < minToken {
			delete(s.eventualRemoved, id)
		}
	}
}

func (c *eventualStateTickCache) frame(s *Server, ch eventualStateChange) (eventualStateFrame, bool, error) {
	key := eventualStateFrameKey{id: ch.id, mask: ch.mask, full: ch.full, public: ch.public, stream: ch.stream}
	if f, ok := c.frames[key]; ok {
		return f, true, nil
	}
	f, live, err := s.eventualFrameForChangeInto(ch, c)
	if err != nil || !live {
		return f, live, err
	}
	if c.frames == nil {
		c.frames = make(map[eventualStateFrameKey]eventualStateFrame)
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
	return s.eventualFrameForChangeInto(ch, nil)
}

func (s *Server) eventualFrameForChangeInto(ch eventualStateChange, cache *eventualStateTickCache) (eventualStateFrame, bool, error) {
	e, ok := s.reg.Get(ch.id)
	if !ok {
		return eventualStateFrame{}, false, nil
	}
	f, live, err := s.eventualFrameForEntityInto(e, ch, cache)
	f.ownerScoped = entityIsOwnerScoped(e)
	return f, live, err
}

func (s *Server) eventualFrameForEntity(e Entity, ch eventualStateChange) (eventualStateFrame, bool, error) {
	return s.eventualFrameForEntityInto(e, ch, nil)
}

func (s *Server) eventualFrameForEntityInto(e Entity, ch eventualStateChange, cache *eventualStateTickCache) (eventualStateFrame, bool, error) {
	if r, ok := e.(*replica); ok {
		return r.eventualFrame(s, ch), true, nil
	}
	if ch.full {
		if ch.public && !entityIsOwnerScoped(e) {
			return eventualStateFrame{}, true, fmt.Errorf("public full for eventual entity %d: missing OwnerScopedEntity", ch.id)
		}
		// The default wrapper copies into an owned stream frame. Reuse the
		// unoccupied tail of the tick buffer for the timed full state without
		// overwriting compact records still referenced by earlier recipients.
		if cache != nil && s.listener.UsesDefaultEntityWrapper() {
			if a, ok := e.(interface {
				fullAppender
				scheduledMovement
			}); ok && a.Golem_DirectFlushSelf() == any(e) {
				start := len(cache.compactBuf)
				buf := a.Golem_AppendFullUpdate(cache.compactBuf, ch.public)
				frame := WrapEntityUpdate(buf[start:])
				cache.compactBuf = buf[:start]
				return eventualStateFrame{stream: frame}, true, nil
			}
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

	var sample uint64
	var handled bool
	var compact []byte
	var err error
	if !ch.stream {
		var buf []byte
		if cache != nil {
			buf = cache.compactBuf
		}
		var out []byte
		out, _, sample, handled, err = registry.EncodeMovement(e, buf, mask, true)
		if err != nil {
			return eventualStateFrame{}, true, err
		}
		if handled && len(out) > len(buf) {
			compact = out[len(buf):len(out):len(out)]
			if cache != nil {
				cache.compactBuf = out
			}
		}
	}
	if !handled && !ch.stream && cache != nil {
		start := len(cache.compactBuf)
		var hasCompact bool
		cache.compactBuf, hasCompact, err = appendCompactDeltaForEntity(e, ch.id, mask, cache.compactBuf)
		if err != nil {
			return eventualStateFrame{}, true, err
		}
		if hasCompact {
			end := len(cache.compactBuf)
			compact = cache.compactBuf[start:end:end]
		}
	} else if !handled && !ch.stream {
		compact, err = compactDeltaForEntity(e, ch.id, mask)
		if err != nil {
			return eventualStateFrame{}, true, err
		}
	}
	if compact != nil {
		payloadLen := golemnet.CompactStateDatagramFramePayloadLen(compact)
		if payloadLen <= golemnet.MovementPayloadBudget(s.movementBatch != 0) {
			f := eventualStateFrame{
				datagram:     compact,
				payloadLen:   payloadLen,
				fitsDatagram: true,
			}
			if s.movementBatch != 0 {
				if !handled {
					sample = registry.CompactMovementTick(e, mask, compact)
				}
				f.age = golemnet.MovementAge(s.movementBatch, sample)
			}
			return f, true, nil
		}
	}

	var data []byte
	if delta, ok := e.(registry.ReplicationDeltaEntity); ok {
		data, err = registry.MovementDelta(e, delta, mask)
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
	if t.frozenRetries && t.hasDirty() {
		s.discardFrozenRetries(sessionID, t)
	}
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
		scratch         = &s.eventualScratch
		streamFrames    = scratch.streamFrames[:0]
		streamChanges   = scratch.streamChanges[:0]
		pendingChanges  = scratch.pendingChanges[:0]
		payloadBuf      *eventualPayloadBuf
		compactReplicas replicaVolume
		retries         uint64
		streamReplicas  replicaStreamBatch
		pendingBytes    int
		stats           eventualStateSendStats
	)
	defer func() {
		clear(streamFrames)
		scratch.pendingChanges = pendingChanges[:0]
		scratch.streamChanges = streamChanges[:0]
		scratch.streamFrames = streamFrames[:0]
		if payloadBuf != nil {
			payloadBuf.Release()
		}
	}()

	timed := s.movementBatch != 0 && s.listener.SessionMovementSamples(sessionID)
	budget := golemnet.MovementPayloadBudget(timed)
	flushPending := func() (bool, error) {
		if len(pendingChanges) == 0 {
			return false, nil
		}
		owned := payloadBuf
		payloadBuf = nil
		if timed {
			owned.buf = golemnet.FinishMovementBatch(owned.buf, s.movementBatch)
		}
		owned.frame[0] = golemnet.SlabFrame{Off: 0, Len: uint32(len(owned.buf))}
		token := s.nextEventualStateToken()
		if err := s.listener.SendEventualSlabOwned(sessionID, token, owned.buf, owned.frame[:], owned); err != nil {
			if isDisconnectedSessionSend(err) {
				return true, nil
			}
			return false, err
		}
		t.markSent(token, pendingChanges)
		s.commitCompact(compactReplicas, retries)
		compactReplicas, retries = replicaVolume{}, 0
		stats.datagramBatchedFrames += len(pendingChanges)
		stats.datagramWirePayloads++
		pendingChanges = pendingChanges[:0]
		pendingBytes = 0
		return false, nil
	}

	outstanding := s.outstandingMasks(t)
	for i := 0; i < count; i++ {
		var ch eventualStateChange
		var frame eventualStateFrame
		var live bool
		if prepared != nil {
			ch = prepared[i].change
		} else {
			ch = changes[i]
		}
		original := ch.mask
		var pendingMask uint64
		if !ch.full && outstanding != nil {
			pendingMask = outstanding.mask(ch.id)
			ch.mask |= s.movementOverlap(ch.id, ch.mask, pendingMask)
		}
		ch.stream = t.needsStream(ch.id, ch.mask)
		if ch.stream {
			ch.mask |= pendingMask
		}
		if prepared != nil && !ch.stream && original == ch.mask {
			frame, live = prepared[i].frame, prepared[i].live
		} else {
			if cache == nil {
				cache = newEventualStateTickCache()
			}
			var err error
			frame, live, err = cache.frame(s, ch)
			if err != nil {
				return stats, err
			}
		}
		if live && frame.stream != nil && pendingMask&^ch.mask != 0 {
			// Ordered fallback retires the older tokens, so cover them all.
			ch.mask |= pendingMask
			if cache == nil {
				cache = newEventualStateTickCache()
			}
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
			if frame.replica != 0 {
				streamReplicas.add(frame.replica, len(frame.stream))
			}
			streamFrames = append(streamFrames, frame.stream)
			streamChanges = append(streamChanges, ch)
			continue
		}
		if pendingBytes > 0 && pendingBytes+frame.payloadLen > budget {
			sessionGone, err := flushPending()
			if err != nil || sessionGone {
				return stats, err
			}
		}
		if payloadBuf == nil {
			payloadBuf = acquireEventualPayloadBuf()
		}
		// Redundant fields belong to their original token. Charging them to
		// every later packet would keep a one-off field alive indefinitely
		// when the RTT exceeds the tick interval.
		ch.mask &= original
		pendingChanges = append(pendingChanges, ch)
		if frame.replica != 0 {
			compactReplicas.add(frame.payloadLen)
			if ch.retry {
				retries++
			}
		}
		if timed {
			payloadBuf.buf = golemnet.AppendMovementFrame(payloadBuf.buf, frame.datagram, frame.age)
		} else {
			payloadBuf.buf = golemnet.AppendCompactStateDatagramFrame(payloadBuf.buf, frame.datagram)
		}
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
		streamReplicas.commit(s)
		for _, ch := range streamChanges {
			t.streamed(ch)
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
	pub := eventualStateChange{id: ch.id, full: ch.full, public: true, retry: ch.retry, stream: ch.stream}
	if !ch.full {
		e, ok := s.reg.Get(ch.id)
		if !ok {
			return pub, eventualStateFrame{}, false, nil
		}
		if r, remote := e.(*replica); remote {
			// A loss can outlive the sample whose mask it carried.
			pub.mask = ch.mask & r.sample.publicFields
		} else {
			pub.mask = e.(registry.OwnerScopedEntity).PublicReplicationMask(ch.mask)
		}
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
