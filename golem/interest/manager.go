package interest

import (
	"iter"
	"maps"
	"math"
	"sort"
	"sync/atomic"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// FOI describes a circular field of interest anchored to an entity. 2D
// entities use the X/Y plane; 3D entities use the X/Z ground plane.
type FOI struct {
	EntityID int64   // the anchor entity whose position centres the FOI
	Radius   float64 // entities within this distance enter the FOI
	Margin   float64 // entities must exceed Radius+Margin to exit (hysteresis)
}

// Diff holds the per-session interest changes computed by a single tick.
type Diff struct {
	Entered []int64          // entity IDs that just became visible
	Stayed  []int64          // entity IDs that remain visible (may or may not be dirty)
	Exited  []int64          // entity IDs that just left visibility
	Space   registry.SpaceID // the session's space for this tick; Entered and Stayed lie inside it
}

// SessionDiffSpan describes one session's slices inside a DiffArena.
type SessionDiffSpan struct {
	SessionID  int64
	Space      registry.SpaceID
	EnterStart int32
	EnterEnd   int32
	StayStart  int32
	StayEnd    int32
	ExitStart  int32
	ExitEnd    int32
	// StayedDirect borrows the stayed prefix of the session's known slots.
	// It excludes new entries even when the session gained entities this tick.
	// Use StayedSlots[StayStart:StayEnd] when this slice is nil.
	StayedDirect []uint32
}

// DiffArena holds a tick's per-session diffs in flat reused slices so callers
// can release interestMu without per-session slice/map allocations.
type DiffArena struct {
	Sessions    []SessionDiffSpan // sorted by SessionID
	BySession   map[int64]int32   // optional caller index, unused by ComputeDiffsInto
	Entered     []int64
	Stayed      []int64  // entity IDs (populated when NeedStayedIDs is true)
	StayedSlots []uint32 // dense entity slots matching Manager.LookupSlot
	Exited      []int64
	// NeedStayedIDs instructs ComputeDiffsInto to also populate Stayed with
	// int64 IDs (for space transitions, datagram updates, ownership refreshes,
	// or EntityResync). Otherwise read StayedDirect or StayedSlots.
	NeedStayedIDs bool
}

// Reset clears the arena while retaining slice capacity.
func (a *DiffArena) Reset() {
	clear(a.Sessions)
	a.Sessions = a.Sessions[:0]
	if len(a.BySession) > 0 {
		clear(a.BySession)
	}
	a.Entered = a.Entered[:0]
	a.Stayed = a.Stayed[:0]
	a.StayedSlots = a.StayedSlots[:0]
	a.Exited = a.Exited[:0]
}

// AppendSessionExited appends extra exit IDs (such as RemoveFOI orphans) to
// sessionID's Exited slice in the sorted arena. Missing sessions are ignored.
func (a *DiffArena) AppendSessionExited(sessionID int64, extra []int64) {
	if len(extra) == 0 {
		return
	}
	idx := sort.Search(len(a.Sessions), func(i int) bool {
		return a.Sessions[i].SessionID >= sessionID
	})
	if idx == len(a.Sessions) || a.Sessions[idx].SessionID != sessionID {
		return
	}
	span := &a.Sessions[idx]
	// Copy existing exits + extra to the end of Exited so other spans stay intact.
	newStart := int32(len(a.Exited))
	a.Exited = append(a.Exited, a.Exited[span.ExitStart:span.ExitEnd]...)
	a.Exited = append(a.Exited, extra...)
	span.ExitStart = newStart
	span.ExitEnd = int32(len(a.Exited))
}

type managerEntitySlot struct {
	entity        registry.Entity
	id            int64
	space         registry.SpaceID
	gridSlot      uint32
	liveIdx       int32 // index into m.liveSlots, -1 when dead
	global        bool
	spatial3D     bool
	alive         bool
	freshAtUpdate uint64  // m.updateSeq when newly added with zero knowers
	knowers       []int64 // session IDs currently knowing this entity
}

type knownEntry struct {
	slot uint32
	id   int64
}

const interestEventRingSize = 128

const certMaxWatch = 12

// interestEvent records an arrival position (spawn or teleport) for kinetic
// bounding certificate validation. Deletes and teleport departures invalidate
// affected sessions directly via entSlots[slot].knowers.
type interestEvent struct {
	x, y float64
}

type certWatchEntry struct {
	id    int64
	gSlot uint32
	known bool
}

type sessionState struct {
	sessionID      int64
	anchorSlot     uint32 // cached manager slot for foi.EntityID
	anchorGridSlot uint32 // cached space-0 Grid slot for foi.EntityID
	anchorEpoch    uint64 // m.structEpoch when anchorGridSlot was validated
	foi            FOI
	space          registry.SpaceID
	knownBits      []uint64
	knownList      []knownEntry
	knownSlots     []uint32 // 1:1 with knownList for fast slice copy on certificate hit
	diff           Diff     // reused by ComputeDiffs / ComputeDiffsFiltered

	// Kinetic bounding certificate with boundary watch list: guarantees
	// Entered == ∅ and Exited == ∅ while dA + (m.cumMaxDisp - certDisp0) <
	// certOuterSlack, no event in eventRing[certEventSeq..m.eventSeq) affected
	// this session, and no watched boundary entity crossed enterR/exitR.
	certValid      bool
	certWatchCount uint8
	certFOI        FOI
	certAnchorX    float64
	certAnchorY    float64
	certDisp0      float64
	certEventSeq   uint64
	certOuterSlack float64
	certWatch      [certMaxWatch]certWatchEntry
}

func (ss *sessionState) hasBit(slot uint32) bool {
	w := int(slot >> 6)
	return w < len(ss.knownBits) && (ss.knownBits[w]&(uint64(1)<<(slot&63))) != 0
}

func (ss *sessionState) setBit(slot uint32) {
	w := int(slot >> 6)
	if w >= len(ss.knownBits) {
		grow := make([]uint64, w+1)
		copy(grow, ss.knownBits)
		ss.knownBits = grow
	}
	ss.knownBits[w] |= uint64(1) << (slot & 63)
}

func (ss *sessionState) clearBit(slot uint32) {
	w := int(slot >> 6)
	if w < len(ss.knownBits) {
		ss.knownBits[w] &^= uint64(1) << (slot & 63)
	}
}

// Manager tracks per-session fields of interest, maintains one spatial hash
// grid per space, and computes per-session visibility diffs each tick.
// Generated 3D entities are projected onto X/Z so PosY remains vertical.
//
// Entities in different spaces never see each other: a session's diff only
// considers the grid and globals of the session's space, which is its FOI
// anchor's space (the last resolved space while the anchor is missing). While
// every entity and session stays in space 0, UpdateGrid and ComputeDiffs run
// the single-space loops without any space bookkeeping.
//
// A missing or global anchor freezes local membership within the session's
// space. Dead entities and entities that left the space still exit. Globals
// continue to follow the visibility filter. Local filtering resumes when
// the anchor returns to the grid.
//
// Only MayHaveSlot supports concurrent reads. Call other methods from the game tick.
type Manager struct {
	frozen           map[int64]struct{} // live spatial members retained without an anchor
	changedAudiences map[int64]struct{}

	slotCounts     *[1 << 14]atomic.Uint32
	grid           *Grid                                 // space 0 grid
	grids          map[registry.SpaceID]*Grid            // grids of spaces other than 0, created on demand
	sessions       map[int64]*sessionState               // sessionID -> state
	sessionList    []*sessionState                       // flat slice for map-free ComputeDiffs iteration
	anchorFOIs     map[int64]map[int64]struct{}          // anchor entity ID -> sessions whose FOI it anchors
	globals        map[int64]uint32                      // space-0 global entity ID -> manager slot
	globalSlots    []uint32                              // space-0 global slots for fast iteration
	globalsBySpace map[registry.SpaceID]map[int64]uint32 // globals of spaces other than 0
	entitySpace    map[int64]registry.SpaceID            // non-zero space of each tracked entity or global
	sessionSpace   map[int64]registry.SpaceID            // non-zero last resolved space of FOI sessions
	spaced         bool                                  // the last UpdateGrid left entities outside space 0
	spacedBuf      []registry.SpacedEntity               // reused AppendSpaced scratch, emptied after each use
	removedGlobals map[int64]struct{}                    // globals deleted since last UpdateGrid (reused)
	allBuf         []registry.Entity                     // reused AppendAll scratch, emptied after each use
	diffs          map[int64]*Diff                       // reused per-session diff map for ComputeDiffs

	// Dense entity slot storage shared across grids, globals, and known bitsets.
	entSlots        []managerEntitySlot
	freeSlots       []uint32
	liveSlots       []uint32         // dense slice of alive entity slots
	slotByID        map[int64]uint32 // live entity ID -> slot
	retiredSlotByID map[int64]uint32 // dead entity IDs still referenced by a session's knownList
	aliveGen        []uint32         // generation stamps for deletion sweeps
	sweepGen        uint32

	// Shared candidate-mark generation array (indexed by manager slot), replacing
	// per-session candidateMarks maps.
	candGen []uint32
	gen     uint32

	// Fast-path UpdateGrid & kinetic bounding certificate state.
	lastReg         *registry.Registry
	lastStructVer   uint64
	updateSeq       uint64
	structEpoch     uint64 // bumped whenever an anchor entity is removed/replaced or grids rebuild
	structBuf       []registry.StructEvent
	enteredSlotsBuf []knownEntry
	cumMaxDisp      float64
	teleportThresh2 float64
	eventRing       [interestEventRingSize]interestEvent
	eventSeq        uint64
	fullInvalidSeq  uint64
}

// EnableSlotFilter enables concurrent negative lookups for event audiences.
// Call before sharing the manager with other goroutines.
func (m *Manager) EnableSlotFilter() {
	if m.slotCounts != nil {
		return
	}
	m.slotCounts = new([1 << 14]atomic.Uint32)
	for id := range m.slotByID {
		m.slotCounts[uint64(id)%uint64(len(m.slotCounts))].Add(1)
	}
	for id := range m.retiredSlotByID {
		m.slotCounts[uint64(id)%uint64(len(m.slotCounts))].Add(1)
	}
}

// MayHaveSlot reports whether a live or retained slot could exist for id.
// It is safe during updates. A positive result requires a locked lookup.
func (m *Manager) MayHaveSlot(id int64) bool {
	return m.slotCounts == nil || m.slotCounts[uint64(id)%uint64(len(m.slotCounts))].Load() != 0
}

// NewManager creates a Manager backed by spatial hash grids with the given cell size.
func NewManager(cellSize float64) *Manager {
	thresh := cellSize * 0.25
	if thresh < 1.0 {
		thresh = 1.0
	}
	return &Manager{
		grid:            NewGrid(cellSize),
		grids:           make(map[registry.SpaceID]*Grid),
		sessions:        make(map[int64]*sessionState),
		anchorFOIs:      make(map[int64]map[int64]struct{}),
		globals:         make(map[int64]uint32),
		globalsBySpace:  make(map[registry.SpaceID]map[int64]uint32),
		entitySpace:     make(map[int64]registry.SpaceID),
		sessionSpace:    make(map[int64]registry.SpaceID),
		removedGlobals:  make(map[int64]struct{}),
		diffs:           make(map[int64]*Diff),
		slotByID:        make(map[int64]uint32),
		teleportThresh2: thresh * thresh,
		structEpoch:     1,
		eventSeq:        1,
		fullInvalidSeq:  1,
	}
}

func (m *Manager) pushEvent(x, y float64) {
	m.eventRing[m.eventSeq&(interestEventRingSize-1)] = interestEvent{x: x, y: y}
	m.eventSeq++
}

func (m *Manager) invalidateKnowers(slot uint32) {
	for _, sid := range m.entSlots[slot].knowers {
		if ss := m.sessions[sid]; ss != nil {
			ss.certValid = false
		}
	}
}

func (m *Manager) invalidateAllCertificates() {
	m.eventSeq++
	m.fullInvalidSeq = m.eventSeq
}

// interestPosition returns the 2D plane coordinates used for field-of-interest
// checks. 3D entities are projected onto X/Z to match Unity-style Y-up worlds.
func interestPosition(e registry.Entity, is3D bool) (float64, float64) {
	if is3D {
		x, _, z := e.(registry.Spatial3DEntity).Position3D()
		return float64(x), float64(z)
	}
	x, y := e.Position()
	return float64(x), float64(y)
}

func (m *Manager) allocSlot(id int64) uint32 {
	if m.retiredSlotByID != nil {
		if slot, ok := m.retiredSlotByID[id]; ok {
			delete(m.retiredSlotByID, id)
			return slot
		}
	}
	// Reclaiming a retired ID above preserves its original count.
	if m.slotCounts != nil {
		m.slotCounts[uint64(id)%uint64(len(m.slotCounts))].Add(1)
	}
	if n := len(m.freeSlots); n > 0 {
		slot := m.freeSlots[n-1]
		m.freeSlots = m.freeSlots[:n-1]
		return slot
	}
	slot := uint32(len(m.entSlots))
	m.entSlots = append(m.entSlots, managerEntitySlot{liveIdx: -1})
	m.candGen = append(m.candGen, 0)
	m.aliveGen = append(m.aliveGen, 0)
	return slot
}

func (m *Manager) maybeFreeDeadSlot(slot uint32) {
	es := &m.entSlots[slot]
	if es.alive || len(es.knowers) > 0 {
		return
	}
	if m.retiredSlotByID != nil {
		delete(m.retiredSlotByID, es.id)
	}
	if m.slotCounts != nil {
		m.slotCounts[uint64(es.id)%uint64(len(m.slotCounts))].Add(^uint32(0))
	}
	es.entity = nil
	es.id = 0
	es.knowers = es.knowers[:0]
	m.freeSlots = append(m.freeSlots, slot)
}

func (m *Manager) addKnown(ss *sessionState, slot uint32, id int64) {
	ss.setBit(slot)
	ss.knownList = append(ss.knownList, knownEntry{slot: slot, id: id})
	ss.knownSlots = append(ss.knownSlots, slot)
	m.entSlots[slot].knowers = append(m.entSlots[slot].knowers, ss.sessionID)
	if m.changedAudiences != nil {
		m.changedAudiences[id] = struct{}{}
	}
}

func (m *Manager) removeKnower(slot uint32, sessionID int64) {
	es := &m.entSlots[slot]
	ks := es.knowers
	for i, sid := range ks {
		if sid == sessionID {
			last := len(ks) - 1
			ks[i] = ks[last]
			es.knowers = ks[:last]
			if m.changedAudiences != nil {
				m.changedAudiences[es.id] = struct{}{}
			}
			break
		}
	}
	if !es.alive && len(es.knowers) == 0 {
		m.maybeFreeDeadSlot(slot)
	}
}

func (m *Manager) removeKnownBySlot(ss *sessionState, slot uint32) {
	ss.clearBit(slot)
	list := ss.knownList
	for i := range list {
		if list[i].slot == slot {
			last := len(list) - 1
			list[i] = list[last]
			ss.knownList = list[:last]
			ss.knownSlots[i] = ss.knownSlots[last]
			ss.knownSlots = ss.knownSlots[:last]
			break
		}
	}
	m.removeKnower(slot, ss.sessionID)
}

func (m *Manager) removeKnownAtIndex(ss *sessionState, idx int) {
	entry := ss.knownList[idx]
	ss.clearBit(entry.slot)
	last := len(ss.knownList) - 1
	ss.knownList[idx] = ss.knownList[last]
	ss.knownList = ss.knownList[:last]
	ss.knownSlots[idx] = ss.knownSlots[last]
	ss.knownSlots = ss.knownSlots[:last]
	m.removeKnower(entry.slot, ss.sessionID)
}

func (m *Manager) nextGen() uint32 {
	m.gen++
	if m.gen == 0 {
		clear(m.candGen)
		m.gen = 1
	}
	return m.gen
}

// nextGen2 reserves two consecutive non-zero generation stamps (g, g+1) so
// computeDiffsIntoFastSingleSpace encodes both "was known" and "visited in
// scan" in m.candGen without touching per-session knownBits.
func (m *Manager) nextGen2() uint32 {
	g := m.gen + 1
	if g == 0 || g+1 == 0 {
		clear(m.candGen)
		g = 1
	}
	m.gen = g + 1
	return g
}

func (m *Manager) nextSweepGen() uint32 {
	m.sweepGen++
	if m.sweepGen == 0 {
		clear(m.aliveGen)
		m.sweepGen = 1
	}
	return m.sweepGen
}

// AssignFOI associates a session with a circular field of interest centred on
// the given entity. The margin provides hysteresis: entities must exceed
// radius+margin to exit the FOI, preventing boundary flicker.
func (m *Manager) AssignFOI(sessionID, entityID int64, radius, margin float64) {
	ss, exists := m.sessions[sessionID]
	if exists {
		m.unindexAnchor(sessionID, ss.foi.EntityID)
	} else {
		ss = &sessionState{
			sessionID:      sessionID,
			anchorSlot:     ^uint32(0),
			anchorGridSlot: ^uint32(0),
		}
		m.sessions[sessionID] = ss
		n := len(m.sessionList)
		if n == 0 || m.sessionList[n-1].sessionID < sessionID {
			m.sessionList = append(m.sessionList, ss)
		} else {
			idx := sort.Search(n, func(i int) bool { return m.sessionList[i].sessionID >= sessionID })
			m.sessionList = append(m.sessionList, nil)
			copy(m.sessionList[idx+1:], m.sessionList[idx:])
			m.sessionList[idx] = ss
		}
	}
	sessions := m.anchorFOIs[entityID]
	if sessions == nil {
		sessions = make(map[int64]struct{}, 1)
		m.anchorFOIs[entityID] = sessions
	}
	sessions[sessionID] = struct{}{}
	ss.foi = FOI{
		EntityID: entityID,
		Radius:   radius,
		Margin:   margin,
	}
	ss.anchorSlot = ^uint32(0)
	ss.anchorGridSlot = ^uint32(0)
	ss.anchorEpoch = 0
	ss.certValid = false
}

// RestoreKnown rebuilds the prior subscription by stable IDs after a Worker
// handoff. Call after UpdateGrid and before computing the first diff.
func (m *Manager) RestoreKnown(sessionID int64, ids map[int64]struct{}) {
	ss := m.sessions[sessionID]
	if ss == nil || len(ss.knownList) != 0 {
		return
	}
	for id := range ids {
		if slot, ok := m.slotByID[id]; ok {
			m.addKnown(ss, slot, id)
		}
	}
	ss.certValid = false
}

// ForgetEntity detaches and returns the sessions that knew a replaced
// entity. Call after UpdateGrid and before the next diff to require fresh
// entries. The caller must reconcile prior recipients that do not re-enter.
func (m *Manager) ForgetEntity(id int64) []int64 {
	slot, ok := m.slotByID[id]
	if !ok {
		return nil
	}
	es := &m.entSlots[slot]
	knowers := es.knowers
	es.knowers = nil
	for _, sid := range knowers {
		ss := m.sessions[sid]
		ss.certValid = false
		m.removeKnownBySlot(ss, slot)
	}
	if m.changedAudiences != nil {
		m.changedAudiences[id] = struct{}{}
	}
	return knowers
}

// RemoveFOI removes a session's field of interest and clears its known set
// and space. It returns the cleared known set (nil without an FOI), which the
// caller now owns: those entities were never exited, so a caller that keeps
// the session can remove them later.
func (m *Manager) RemoveFOI(sessionID int64) map[int64]struct{} {
	ss, ok := m.sessions[sessionID]
	if !ok {
		return nil
	}
	m.unindexAnchor(sessionID, ss.foi.EntityID)
	known := make(map[int64]struct{}, len(ss.knownList))
	for _, entry := range ss.knownList {
		known[entry.id] = struct{}{}
		m.removeKnower(entry.slot, sessionID)
	}
	delete(m.frozen, sessionID)
	delete(m.sessions, sessionID)
	delete(m.diffs, sessionID)
	delete(m.sessionSpace, sessionID)
	idx := sort.Search(len(m.sessionList), func(i int) bool { return m.sessionList[i].sessionID >= sessionID })
	if idx < len(m.sessionList) && m.sessionList[idx].sessionID == sessionID {
		copy(m.sessionList[idx:], m.sessionList[idx+1:])
		m.sessionList[len(m.sessionList)-1] = nil
		m.sessionList = m.sessionList[:len(m.sessionList)-1]
	}
	return known
}

func (m *Manager) unindexAnchor(sessionID, entityID int64) {
	sessions := m.anchorFOIs[entityID]
	delete(sessions, sessionID)
	if len(sessions) == 0 {
		delete(m.anchorFOIs, entityID)
	}
}

// AppendAnchoredSessions appends to dst the sessions whose field of interest
// is anchored to entityID, in no particular order, and returns the extended
// slice.
func (m *Manager) AppendAnchoredSessions(dst []int64, entityID int64) []int64 {
	for sid := range m.anchorFOIs[entityID] {
		dst = append(dst, sid)
	}
	return dst
}

// HasFOI reports whether a session has an assigned field of interest.
func (m *Manager) HasFOI(sessionID int64) bool {
	_, ok := m.sessions[sessionID]
	return ok
}

// SessionFOI returns a copy of the session's field of interest.
func (m *Manager) SessionFOI(sessionID int64) (FOI, bool) {
	ss, ok := m.sessions[sessionID]
	if !ok {
		return FOI{}, false
	}
	return ss.foi, true
}

// SessionSpace returns the space of a session with an FOI as of the last
// ComputeDiffs call (or SetSessionSpace), and 0 for sessions without an FOI.
func (m *Manager) SessionSpace(sessionID int64) registry.SpaceID {
	return m.sessionSpace[sessionID]
}

// SetSessionSpace sets the space a session with an FOI keeps while its anchor
// is missing from every grid and global set. ComputeDiffs replaces it with the
// anchor's space whenever the anchor resolves. It is a no-op for sessions
// without an FOI.
func (m *Manager) SetSessionSpace(sessionID int64, space registry.SpaceID) {
	ss, ok := m.sessions[sessionID]
	if !ok {
		return
	}
	ss.space = space
	m.setSessionSpace(sessionID, space)
}

func (m *Manager) setSessionSpace(sessionID int64, space registry.SpaceID) {
	if space == 0 {
		delete(m.sessionSpace, sessionID)
		return
	}
	m.sessionSpace[sessionID] = space
}

// Known returns a snapshot of the set of entity IDs currently known to a session.
// Returns nil if the session has no FOI.
func (m *Manager) Known(sessionID int64) map[int64]struct{} {
	ss, ok := m.sessions[sessionID]
	if !ok {
		return nil
	}
	out := make(map[int64]struct{}, len(ss.knownList))
	for _, entry := range ss.knownList {
		out[entry.id] = struct{}{}
	}
	return out
}

// SessionKnows reports whether sessionID currently has entityID in its known set.
func (m *Manager) SessionKnows(sessionID, entityID int64) bool {
	ss, ok := m.sessions[sessionID]
	if !ok {
		return false
	}
	if slot, ok := m.slotByID[entityID]; ok {
		return ss.hasBit(slot)
	}
	if m.retiredSlotByID != nil {
		if slot, ok := m.retiredSlotByID[entityID]; ok {
			return ss.hasBit(slot)
		}
	}
	return false
}

// RefreshAudiences copies changes in the inverse index into a reusable map
// before the next interest pass. Supply an empty map on the first call and
// keep using that map for each subsequent pass. Only changed entries are copied.
func (m *Manager) RefreshAudiences(dst map[int64][]int64) {
	if m.changedAudiences == nil {
		m.changedAudiences = make(map[int64]struct{})
		for i := range m.entSlots {
			if e := &m.entSlots[i]; len(e.knowers) != 0 {
				dst[e.id] = append([]int64(nil), e.knowers...)
			}
		}
		return
	}
	for id := range m.changedAudiences {
		if ids := m.AppendSessionsKnowing(dst[id][:0], id); len(ids) != 0 {
			dst[id] = ids
		} else {
			delete(dst, id)
		}
	}
	clear(m.changedAudiences)
}

// AppendSessionsKnowing appends to dst the IDs of all FOI sessions that
// currently know entityID, in no particular order, using the inverse index.
func (m *Manager) AppendSessionsKnowing(dst []int64, entityID int64) []int64 {
	if slot, ok := m.slotByID[entityID]; ok {
		return append(dst, m.entSlots[slot].knowers...)
	}
	if m.retiredSlotByID != nil {
		if slot, ok := m.retiredSlotByID[entityID]; ok {
			return append(dst, m.entSlots[slot].knowers...)
		}
	}
	return dst
}

// LookupSlot returns the dense manager slot currently assigned to entityID.
// Valid across a single tick's replication pass after UpdateGrid.
func (m *Manager) LookupSlot(entityID int64) (uint32, bool) {
	slot, ok := m.slotByID[entityID]
	return slot, ok
}

// SlotCapacity returns the upper bound (exclusive) on dense entity slot indices.
func (m *Manager) SlotCapacity() int {
	return len(m.entSlots)
}

func (m *Manager) addLiveSlot(slot uint32) {
	es := &m.entSlots[slot]
	es.liveIdx = int32(len(m.liveSlots))
	m.liveSlots = append(m.liveSlots, slot)
}

func (m *Manager) removeLiveSlot(slot uint32) {
	es := &m.entSlots[slot]
	idx := int(es.liveIdx)
	if idx < 0 {
		return
	}
	last := len(m.liveSlots) - 1
	if idx != last {
		moved := m.liveSlots[last]
		m.liveSlots[idx] = moved
		m.entSlots[moved].liveIdx = int32(idx)
	}
	m.liveSlots = m.liveSlots[:last]
	es.liveIdx = -1
}

func (m *Manager) addSpace0Global(id int64, slot uint32) {
	m.globals[id] = slot
	m.globalSlots = append(m.globalSlots, slot)
}

func (m *Manager) removeSpace0Global(id int64, slot uint32) {
	delete(m.globals, id)
	for i, s := range m.globalSlots {
		if s == slot {
			last := len(m.globalSlots) - 1
			m.globalSlots[i] = m.globalSlots[last]
			m.globalSlots = m.globalSlots[:last]
			return
		}
	}
}

func (m *Manager) deleteEntitySlot(slot uint32) {
	es := &m.entSlots[slot]
	if len(m.anchorFOIs[es.id]) > 0 {
		m.structEpoch++
	}
	if es.global {
		if es.space == 0 {
			m.removeSpace0Global(es.id, slot)
		} else {
			m.removeGlobal(es.id, es.space)
		}
		m.removedGlobals[es.id] = struct{}{}
	} else {
		if g := m.gridIn(es.space); g != nil {
			g.removeSlot(es.gridSlot)
		}
	}
	if es.space != 0 {
		delete(m.entitySpace, es.id)
	}
	delete(m.slotByID, es.id)
	m.removeLiveSlot(slot)
	es.alive = false
	es.freshAtUpdate = 0
	es.entity = nil
	if len(es.knowers) == 0 {
		m.maybeFreeDeadSlot(slot)
	} else {
		if m.retiredSlotByID == nil {
			m.retiredSlotByID = make(map[int64]uint32)
		}
		m.retiredSlotByID[es.id] = slot
	}
}

// IsFreshThisTick reports whether slot was newly added with zero knowers during
// the most recent UpdateGrid call, guaranteeing it cannot appear in any
// session's Stayed set for this tick.
func (m *Manager) IsFreshThisTick(slot uint32) bool {
	return m.updateSeq != 0 && uint(slot) < uint(len(m.entSlots)) && m.entSlots[slot].freshAtUpdate == m.updateSeq
}

// Bind the publication once so position reads can walk grid slots in
// order, independently of the dirty queue and the manager's slot order.
func (m *Manager) bindSlot(reg *registry.Registry, slot uint32, es *managerEntitySlot) {
	reg.SetInterestSlot(es.id, slot)
	if !es.global {
		src := &m.grid.meta[es.gridSlot]
		src.source = es.entity
		src.spatial3D = es.spatial3D
	}
}

// UpdateGrid synchronises the spatial grids with the current registry state.
// Inserts new entities, removes stale ones, and moves existing ones, including
// between the grids of different spaces. Globals that leave the registry are
// recorded in removedGlobals for the next ComputeDiffs pass so known sessions
// emit Exited even when the FOI anchor is not on a spatial grid. While every
// entity is in space 0 it runs the single-space loop without space lookups.
func (m *Manager) UpdateGrid(reg *registry.Registry) {
	m.updateSeq++
	if m.spaced || reg.SpacesInUse() {
		m.lastReg = nil
		m.structEpoch++
		m.invalidateAllCertificates()
		m.updateGridSpaced(reg)
		return
	}

	// Incremental single-space path: consumes only structural add/remove events
	// since the previous call instead of copying and rescanning every entity.
	if reg == m.lastReg {
		events, curVer, covered := reg.ReadStructEvents(m.lastStructVer, m.structBuf[:0])
		if covered {
			if len(m.removedGlobals) > 0 {
				clear(m.removedGlobals)
			}
			var addedFresh map[int64]struct{}
			var prevGlobalRemoved map[int64]struct{}
			for i := range events {
				ev := &events[i]
				if ev.Kind == registry.StructAdded {
					e := ev.Entity
					id := ev.ID
					delete(m.removedGlobals, id)
					isGlobal := e.IsGlobal()
					if slot, exists := m.slotByID[id]; exists {
						m.structEpoch++
						es := &m.entSlots[slot]
						es.entity = e
						es.freshAtUpdate = 0
						_, es.spatial3D = e.(registry.Spatial3DEntity)
						if isGlobal {
							if !es.global {
								m.grid.removeSlot(es.gridSlot)
								es.global = true
								m.addSpace0Global(id, slot)
							}
							m.bindSlot(reg, slot, es)
							m.invalidateAllCertificates()
						} else {
							x, y := interestPosition(e, es.spatial3D)
							if es.global {
								m.removeSpace0Global(id, slot)
								es.global = false
								es.gridSlot = m.grid.insertWithMSlot(id, x, y, slot)
								m.invalidateAllCertificates()
							} else {
								m.invalidateKnowers(slot)
								m.grid.moveSlot(es.gridSlot, x, y)
								m.pushEvent(x, y)
							}
							m.bindSlot(reg, slot, es)
						}
						continue
					}
					if _, hadPrev := prevGlobalRemoved[id]; !hadPrev {
						if addedFresh == nil {
							addedFresh = make(map[int64]struct{}, 2)
						}
						addedFresh[id] = struct{}{}
					}
					slot := m.allocSlot(id)
					_, is3D := e.(registry.Spatial3DEntity)
					es := &m.entSlots[slot]
					es.entity = e
					es.id = id
					es.space = 0
					es.global = isGlobal
					es.spatial3D = is3D
					es.alive = true
					if len(es.knowers) == 0 {
						es.freshAtUpdate = m.updateSeq
					} else {
						es.freshAtUpdate = 0
					}
					m.slotByID[id] = slot
					m.addLiveSlot(slot)
					if isGlobal {
						m.addSpace0Global(id, slot)
						m.bindSlot(reg, slot, es)
						m.invalidateAllCertificates()
					} else {
						x, y := interestPosition(e, is3D)
						es.gridSlot = m.grid.insertWithMSlot(id, x, y, slot)
						m.bindSlot(reg, slot, es)
						m.pushEvent(x, y)
					}
				} else if ev.Kind == registry.StructRemoved {
					if slot, ok := m.slotByID[ev.ID]; ok {
						wasGlobal := m.entSlots[slot].global
						m.invalidateKnowers(slot)
						m.deleteEntitySlot(slot)
						if wasGlobal {
							if _, fresh := addedFresh[ev.ID]; fresh {
								delete(m.removedGlobals, ev.ID)
							} else {
								if prevGlobalRemoved == nil {
									prevGlobalRemoved = make(map[int64]struct{}, 2)
								}
								prevGlobalRemoved[ev.ID] = struct{}{}
							}
							m.invalidateAllCertificates()
						}
					}
				}
			}
			for id := range prevGlobalRemoved {
				if _, live := m.slotByID[id]; !live {
					m.removedGlobals[id] = struct{}{}
				} else {
					delete(m.removedGlobals, id)
				}
			}
			clear(events)
			m.structBuf = events[:0]
			m.lastStructVer = curVer

			grid := m.grid
			slots := m.entSlots
			gSlots := grid.slots
			thresh2 := m.teleportThresh2
			tickMaxStep2 := 0.0

			// FlushAll may drain the dirty queue before UpdateGrid. Each manager
			// compares the published positions against its own last observations.
			if reg.AllDirectReporters() && len(grid.meta) <= 2*grid.count {
				for i := range grid.meta {
					src := &grid.meta[i]
					if !src.alive {
						continue
					}
					var px, py float32
					if src.spatial3D {
						px, _, py = src.source.(registry.Spatial3DEntity).Position3D()
					} else {
						px, py = src.source.Position()
					}
					gs := &gSlots[i]
					x, y := float64(px), float64(py)
					if gs.x == x && gs.y == y {
						continue
					}
					dx, dy := x-gs.x, y-gs.y
					d2 := dx*dx + dy*dy
					if d2 > thresh2 {
						m.invalidateKnowers(src.mSlot)
						m.pushEvent(x, y)
					} else if d2 > tickMaxStep2 {
						tickMaxStep2 = d2
					}
					grid.moveSlot(uint32(i), x, y)
				}
				if tickMaxStep2 > 0 {
					m.cumMaxDisp += math.Sqrt(tickMaxStep2)
				}
				return
			}
			for _, slot := range m.liveSlots {
				es := &slots[slot]
				e := es.entity
				if e.IsGlobal() != es.global {
					m.structEpoch++
					if e.IsGlobal() {
						grid.removeSlot(es.gridSlot)
						es.global = true
						m.addSpace0Global(es.id, slot)
					} else {
						m.removeSpace0Global(es.id, slot)
						es.global = false
						x, y := interestPosition(e, es.spatial3D)
						es.gridSlot = grid.insertWithMSlot(es.id, x, y, slot)
						m.bindSlot(reg, slot, es)
						gSlots = grid.slots
					}
					m.invalidateAllCertificates()
					continue
				}
				if es.global {
					continue
				}
				// Keep projection inline in the per-entity scans. The compiler
				// cannot inline interestPosition across both interface calls.
				var px, py float32
				if es.spatial3D {
					px, _, py = e.(registry.Spatial3DEntity).Position3D()
				} else {
					px, py = e.Position()
				}
				x, y := float64(px), float64(py)
				gs := &gSlots[es.gridSlot]
				if gs.x != x || gs.y != y {
					dx := x - gs.x
					dy := y - gs.y
					d2 := dx*dx + dy*dy
					if d2 > thresh2 {
						m.invalidateKnowers(slot)
						m.pushEvent(x, y)
					} else if d2 > tickMaxStep2 {
						tickMaxStep2 = d2
					}
					grid.moveSlot(es.gridSlot, x, y)
				}
			}
			if tickMaxStep2 > 0 {
				m.cumMaxDisp += math.Sqrt(tickMaxStep2)
			}
			return
		}
		clear(events)
		m.structBuf = events[:0]
	}

	m.structEpoch++
	m.invalidateAllCertificates()
	structVer := reg.StructVersion()
	m.allBuf = reg.AppendAll(m.allBuf[:0])
	defer func() { clear(m.allBuf); m.allBuf = m.allBuf[:0] }()
	if reg.SpacesInUse() {
		m.lastReg = nil
		m.updateGridSpaced(reg)
		return
	}

	if len(m.removedGlobals) > 0 {
		clear(m.removedGlobals)
	}
	before := len(m.liveSlots)
	added := 0
	for _, e := range m.allBuf {
		id := e.EntityID()
		isGlobal := e.IsGlobal()
		if slot, ok := m.slotByID[id]; ok {
			es := &m.entSlots[slot]
			es.freshAtUpdate = 0
			es.entity = e
			_, es.spatial3D = e.(registry.Spatial3DEntity)
			if isGlobal {
				if !es.global {
					m.grid.removeSlot(es.gridSlot)
					es.global = true
					m.addSpace0Global(id, slot)
				}
				m.bindSlot(reg, slot, es)
				continue
			}
			x, y := interestPosition(e, es.spatial3D)
			if es.global {
				m.removeSpace0Global(id, slot)
				es.global = false
				es.gridSlot = m.grid.insertWithMSlot(id, x, y, slot)
			} else {
				gs := &m.grid.slots[es.gridSlot]
				if gs.x != x || gs.y != y {
					m.grid.moveSlot(es.gridSlot, x, y)
				}
			}
			m.bindSlot(reg, slot, es)
			continue
		}

		// New entity.
		added++
		slot := m.allocSlot(id)
		_, is3D := e.(registry.Spatial3DEntity)
		es := &m.entSlots[slot]
		es.entity = e
		es.id = id
		es.space = 0
		es.global = isGlobal
		es.spatial3D = is3D
		es.alive = true
		if len(es.knowers) == 0 {
			es.freshAtUpdate = m.updateSeq
		} else {
			es.freshAtUpdate = 0
		}
		m.slotByID[id] = slot
		m.addLiveSlot(slot)
		if isGlobal {
			m.addSpace0Global(id, slot)
			m.bindSlot(reg, slot, es)
		} else {
			x, y := interestPosition(e, is3D)
			es.gridSlot = m.grid.insertWithMSlot(id, x, y, slot)
			m.bindSlot(reg, slot, es)
		}
	}

	if before+added != len(m.allBuf) {
		gen := m.nextSweepGen()
		for _, e := range m.allBuf {
			m.aliveGen[m.slotByID[e.EntityID()]] = gen
		}
		for i := len(m.liveSlots) - 1; i >= 0; i-- {
			slot := m.liveSlots[i]
			if m.aliveGen[slot] != gen {
				m.deleteEntitySlot(slot)
			}
		}
	}

	m.lastReg = reg
	m.lastStructVer = structVer
}

// updateGridSpaced is UpdateGrid with per-entity spaces.
func (m *Manager) updateGridSpaced(reg *registry.Registry) {
	m.spacedBuf = reg.AppendSpaced(m.spacedBuf[:0])

	if len(m.removedGlobals) > 0 {
		clear(m.removedGlobals)
	}
	before := len(m.liveSlots)
	added := 0
	for i := range m.spacedBuf {
		e, space := m.spacedBuf[i].Entity, m.spacedBuf[i].Space
		id := e.EntityID()
		isGlobal := e.IsGlobal()

		if slot, ok := m.slotByID[id]; ok {
			es := &m.entSlots[slot]
			es.entity = e
			_, es.spatial3D = e.(registry.Spatial3DEntity)
			if isGlobal {
				if es.global && es.space == space {
					continue
				}
				if es.global {
					if es.space == 0 {
						m.removeSpace0Global(id, slot)
					} else {
						m.removeGlobal(id, es.space)
					}
				} else {
					if g := m.gridIn(es.space); g != nil {
						g.removeSlot(es.gridSlot)
					}
				}
				es.global = true
				es.space = space
				m.addGlobal(id, slot, space)
				m.setEntitySpace(id, space)
				continue
			}

			var px, py float32
			if es.spatial3D {
				px, _, py = e.(registry.Spatial3DEntity).Position3D()
			} else {
				px, py = e.Position()
			}
			x, y := float64(px), float64(py)
			if !es.global && es.space == space {
				g := m.gridIn(space)
				gs := &g.slots[es.gridSlot]
				if gs.x != x || gs.y != y {
					g.moveSlot(es.gridSlot, x, y)
				}
				continue
			}
			if es.global {
				if es.space == 0 {
					m.removeSpace0Global(id, slot)
				} else {
					m.removeGlobal(id, es.space)
				}
			} else if g := m.gridIn(es.space); g != nil {
				g.removeSlot(es.gridSlot)
			}
			es.global = false
			es.space = space
			m.setEntitySpace(id, space)
			es.gridSlot = m.gridFor(space).insertWithMSlot(id, x, y, slot)
			continue
		}

		// New entity.
		added++
		slot := m.allocSlot(id)
		_, is3D := e.(registry.Spatial3DEntity)
		es := &m.entSlots[slot]
		es.entity = e
		es.id = id
		es.space = space
		es.global = isGlobal
		es.spatial3D = is3D
		es.alive = true
		m.slotByID[id] = slot
		m.addLiveSlot(slot)
		m.setEntitySpace(id, space)
		if isGlobal {
			m.addGlobal(id, slot, space)
		} else {
			x, y := interestPosition(e, is3D)
			es.gridSlot = m.gridFor(space).insertWithMSlot(id, x, y, slot)
		}
	}

	if before+added != len(m.spacedBuf) {
		gen := m.nextSweepGen()
		for i := range m.spacedBuf {
			m.aliveGen[m.slotByID[m.spacedBuf[i].Entity.EntityID()]] = gen
		}
		for i := len(m.liveSlots) - 1; i >= 0; i-- {
			slot := m.liveSlots[i]
			if m.aliveGen[slot] != gen {
				m.deleteEntitySlot(slot)
			}
		}
	}
	for space, g := range m.grids {
		if g.count == 0 {
			delete(m.grids, space)
		}
	}
	m.spaced = len(m.entitySpace) > 0
	clear(m.spacedBuf)
	m.spacedBuf = m.spacedBuf[:0]
}

// gridFor returns the grid of space, creating it on first use.
func (m *Manager) gridFor(space registry.SpaceID) *Grid {
	if space == 0 {
		return m.grid
	}
	g := m.grids[space]
	if g == nil {
		g = NewGrid(m.grid.cellSize)
		m.grids[space] = g
	}
	return g
}

// gridIn returns the grid of space, or nil when no entity has used it.
func (m *Manager) gridIn(space registry.SpaceID) *Grid {
	if space == 0 {
		return m.grid
	}
	return m.grids[space]
}

func (m *Manager) addGlobal(id int64, slot uint32, space registry.SpaceID) {
	if space == 0 {
		m.addSpace0Global(id, slot)
		return
	}
	set := m.globalsBySpace[space]
	if set == nil {
		set = make(map[int64]uint32)
		m.globalsBySpace[space] = set
	}
	set[id] = slot
}

func (m *Manager) removeGlobal(id int64, space registry.SpaceID) bool {
	if space == 0 {
		slot, ok := m.globals[id]
		if !ok {
			return false
		}
		m.removeSpace0Global(id, slot)
		return true
	}
	set := m.globalsBySpace[space]
	if _, ok := set[id]; !ok {
		return false
	}
	delete(set, id)
	if len(set) == 0 {
		delete(m.globalsBySpace, space)
	}
	return true
}

func (m *Manager) globalsIn(space registry.SpaceID) map[int64]uint32 {
	if space == 0 {
		return m.globals
	}
	return m.globalsBySpace[space]
}

func (m *Manager) setEntitySpace(id int64, space registry.SpaceID) {
	if space == 0 {
		delete(m.entitySpace, id)
		return
	}
	m.entitySpace[id] = space
}

// live reports whether the last UpdateGrid saw entity id.
func (m *Manager) live(id int64) bool {
	_, ok := m.slotByID[id]
	return ok
}

// anchorSpace resolves the space of an FOI anchor that is on a grid or global.
func (m *Manager) anchorSpace(id int64) (registry.SpaceID, bool) {
	slot, ok := m.slotByID[id]
	if !ok {
		return 0, false
	}
	return m.entSlots[slot].space, true
}

// ResumingViews returns frozen views whose spatial anchor is valid again.
// Call after UpdateGrid and before computing the new diff.
func (m *Manager) ResumingViews() []int64 {
	return m.ResumingViewsWhere(nil)
}

// ResumingViewsWhere thaws all resolved views, returning only those with a
// matching known entity. A nil predicate selects every resolved view.
func (m *Manager) ResumingViewsWhere(match func(int64, int64) bool) []int64 {
	var ids []int64
	for sid := range m.frozen {
		ss := m.sessions[sid]
		if slot, ok := m.slotByID[ss.foi.EntityID]; ok && !m.entSlots[slot].global {
			delete(m.frozen, sid)
			if match == nil {
				ids = append(ids, sid)
				continue
			}
			for _, entry := range ss.knownList {
				if match(sid, entry.id) {
					ids = append(ids, sid)
					break
				}
			}
		}
	}
	return ids
}

// FrozenViews iterates sessions whose spatial members are held without an anchor.
// Consume the iterator before modifying the manager.
func (m *Manager) FrozenViews() iter.Seq[int64] { return maps.Keys(m.frozen) }

// ViewFrozen reports whether local members are held without a spatial anchor.
func (m *Manager) ViewFrozen(sid int64) bool {
	_, frozen := m.frozen[sid]
	return frozen
}

func (m *Manager) freeze(ss *sessionState) {
	if len(ss.knownList) == 0 {
		return
	}
	if m.frozen == nil {
		m.frozen = make(map[int64]struct{})
	}
	m.frozen[ss.sessionID] = struct{}{}
}

// ComputeDiffs returns the per-session interest Diff for every session that has
// an assigned FOI. It also updates the internal known sets. The returned Diff
// values are reused between calls, so callers must consume them before the
// next ComputeDiffs invocation.
func (m *Manager) ComputeDiffs() map[int64]*Diff {
	return m.ComputeDiffsFiltered(nil)
}

// ComputeDiffsFiltered is ComputeDiffs with an optional allow predicate applied
// before Entered/Stayed.
func (m *Manager) ComputeDiffsFiltered(allow func(sessionID, entityID int64) bool) map[int64]*Diff {
	diffs := m.diffs
	clear(diffs)
	spaced := m.spaced || len(m.sessionSpace) > 0

	for _, ss := range m.sessionList {
		diff := &ss.diff
		diff.Entered = diff.Entered[:0]
		diff.Stayed = diff.Stayed[:0]
		diff.Exited = diff.Exited[:0]
		diff.Space = 0

		m.computeSessionDiff(ss, spaced, allow,
			func(id int64) { diff.Entered = append(diff.Entered, id) },
			func(_ uint32, id int64) { diff.Stayed = append(diff.Stayed, id) },
			func(id int64) { diff.Exited = append(diff.Exited, id) },
			&diff.Space,
		)
		diffs[ss.sessionID] = diff
	}

	return diffs
}

// ComputeDiffsInto computes per-session diffs for every FOI session directly
// into arena, avoiding both per-session Diff map allocation and a subsequent
// snapshot of the diff map. Consume borrowed StayedDirect views before the
// next diff or change to the session's known set. Set arena.NeedStayedIDs
// to populate both Stayed and StayedSlots for every session.
func (m *Manager) ComputeDiffsInto(arena *DiffArena, allow func(sessionID, entityID int64) bool) {
	arena.Reset()
	spaced := m.spaced || len(m.sessionSpace) > 0
	needIDs := arena.NeedStayedIDs

	if !spaced && allow == nil && len(m.globalSlots) == 0 && len(m.removedGlobals) == 0 {
		// Ultra-fast single-space, no-visibility-groups, no-globals path.
		m.computeDiffsIntoFastSingleSpace(arena, needIDs)
		return
	}

	for _, ss := range m.sessionList {
		enterStart := int32(len(arena.Entered))
		stayStart := int32(len(arena.StayedSlots))
		exitStart := int32(len(arena.Exited))
		var space registry.SpaceID

		m.computeSessionDiff(ss, spaced, allow,
			func(id int64) { arena.Entered = append(arena.Entered, id) },
			func(slot uint32, id int64) {
				arena.StayedSlots = append(arena.StayedSlots, slot)
				if needIDs {
					arena.Stayed = append(arena.Stayed, id)
				}
			},
			func(id int64) { arena.Exited = append(arena.Exited, id) },
			&space,
		)

		arena.Sessions = append(arena.Sessions, SessionDiffSpan{
			SessionID:  ss.sessionID,
			Space:      space,
			EnterStart: enterStart,
			EnterEnd:   int32(len(arena.Entered)),
			StayStart:  stayStart,
			StayEnd:    int32(len(arena.StayedSlots)),
			ExitStart:  exitStart,
			ExitEnd:    int32(len(arena.Exited)),
		})
	}
}

// computeDiffsIntoFastSingleSpace is the inlined zero-closure, zero-map fast
// path for single-space servers with no visibility groups and no global entities.
// It uses exact kinetic bounding certificates with a bounded boundary watch
// list so sessions whose anchor and nearby entities cannot have crossed the
// enter or exit boundary skip spatial scanning while producing mathematically
// identical Entered/Stayed/Exited sets.
func (m *Manager) computeDiffsIntoFastSingleSpace(arena *DiffArena, needIDs bool) {
	grid := m.grid
	overflowEmpty := len(grid.overflow) == 0
	denseW := grid.denseW
	dMinX := grid.denseMinX
	dMaxX := dMinX + denseW - 1
	dMinY := grid.denseMinY
	dMaxY := dMinY + grid.denseH - 1
	denseCells := grid.denseCells
	invCell := grid.invCellSize
	candGen := m.candGen
	entSlots := m.entSlots
	gSlots := grid.slots
	gMeta := grid.meta
	cumDisp := m.cumMaxDisp
	curEventSeq := m.eventSeq
	fullInvalidSeq := m.fullInvalidSeq
	structEpoch := m.structEpoch
	enteredBuf := m.enteredSlotsBuf[:0]

	for _, ss := range m.sessionList {
		enterStart := int32(len(arena.Entered))
		stayStart := int32(len(arena.StayedSlots))
		exitStart := int32(len(arena.Exited))

		var fx, fy float64
		if ss.anchorEpoch == structEpoch && ss.anchorGridSlot != ^uint32(0) {
			gs := &gSlots[ss.anchorGridSlot]
			fx, fy = gs.x, gs.y
		} else {
			anchorSlot := ss.anchorSlot
			anchorOK := uint(anchorSlot) < uint(len(entSlots)) && entSlots[anchorSlot].alive && entSlots[anchorSlot].id == ss.foi.EntityID
			if !anchorOK {
				anchorSlot, anchorOK = m.slotByID[ss.foi.EntityID]
				if anchorOK {
					ss.anchorSlot = anchorSlot
				} else {
					ss.anchorSlot = ^uint32(0)
				}
			}
			if !anchorOK || entSlots[anchorSlot].global {
				ss.anchorGridSlot = ^uint32(0)
				ss.anchorEpoch = 0
				ss.certValid = false
				m.freeze(ss)
				// Missing anchor: exit dead known entities, freeze live ones.
				for i := len(ss.knownList) - 1; i >= 0; i-- {
					entry := ss.knownList[i]
					if !entSlots[entry.slot].alive {
						arena.Exited = append(arena.Exited, entry.id)
						m.removeKnownAtIndex(ss, i)
					}
				}
				arena.Sessions = append(arena.Sessions, SessionDiffSpan{
					SessionID:  ss.sessionID,
					EnterStart: enterStart,
					EnterEnd:   int32(len(arena.Entered)),
					StayStart:  stayStart,
					StayEnd:    int32(len(arena.StayedSlots)),
					ExitStart:  exitStart,
					ExitEnd:    int32(len(arena.Exited)),
				})
				continue
			}
			gSlot := entSlots[anchorSlot].gridSlot
			ss.anchorGridSlot = gSlot
			ss.anchorEpoch = structEpoch
			gs := &gSlots[gSlot]
			fx, fy = gs.x, gs.y
		}

		// Kinetic certificate check: exact triangle-inequality bound plus
		// explicit checks on the bounded boundary watch list.
		if ss.certValid && ss.certFOI == ss.foi && ss.certEventSeq >= fullInvalidSeq && (curEventSeq-ss.certEventSeq) <= interestEventRingSize {
			adx := fx - ss.certAnchorX
			ady := fy - ss.certAnchorY
			dA := math.Sqrt(adx*adx + ady*ady)
			dMax := cumDisp - ss.certDisp0
			budget := dA + dMax
			if budget < ss.certOuterSlack-1e-6 {
				valid := true
				allForeverSafe := true
				if ss.certEventSeq < curEventSeq {
					enterReach := ss.foi.Radius + budget + 1e-6
					enterReach2 := enterReach * enterReach
					safeR := ss.foi.Radius + ss.certOuterSlack + 1e-6
					safeR2 := safeR * safeR
					ax, ay := ss.certAnchorX, ss.certAnchorY
					for seq := ss.certEventSeq; seq < curEventSeq; seq++ {
						ev := m.eventRing[seq&(interestEventRingSize-1)]
						edx := ev.x - fx
						if edx < 0 {
							edx = -edx
						}
						if edx <= enterReach {
							edy := ev.y - fy
							if edy < 0 {
								edy = -edy
							}
							if edy <= enterReach && edx*edx+edy*edy <= enterReach2 {
								valid = false
								break
							}
						}
						if allForeverSafe {
							cdx := ev.x - ax
							cdy := ev.y - ay
							if cdx*cdx+cdy*cdy <= safeR2 {
								allForeverSafe = false
							}
						}
					}
				}
				if valid && ss.certWatchCount > 0 {
					enterR2 := ss.foi.Radius * ss.foi.Radius
					exitR := ss.foi.Radius + ss.foi.Margin
					exitR2 := exitR * exitR
					nWatch := int(ss.certWatchCount)
					for k := 0; k < nWatch; k++ {
						w := &ss.certWatch[k]
						gm := &gMeta[w.gSlot]
						if !gm.alive || gm.id != w.id {
							valid = false
							break
						}
						wgs := &gSlots[w.gSlot]
						wdx := wgs.x - fx
						wdy := wgs.y - fy
						wd2 := wdx*wdx + wdy*wdy
						if w.known {
							if wd2 > exitR2 {
								valid = false
								break
							}
						} else {
							if wd2 <= enterR2 {
								valid = false
								break
							}
						}
					}
				}
				if valid {
					if ss.certEventSeq < curEventSeq && allForeverSafe {
						ss.certEventSeq = curEventSeq
					}
					if needIDs {
						arena.StayedSlots = append(arena.StayedSlots, ss.knownSlots...)
						for _, entry := range ss.knownList {
							arena.Stayed = append(arena.Stayed, entry.id)
						}
						arena.Sessions = append(arena.Sessions, SessionDiffSpan{
							SessionID:  ss.sessionID,
							EnterStart: enterStart,
							EnterEnd:   enterStart,
							StayStart:  stayStart,
							StayEnd:    int32(len(arena.StayedSlots)),
							ExitStart:  exitStart,
							ExitEnd:    exitStart,
						})
					} else {
						// Zero-copy view of ss.knownSlots (immutable until next tick's ComputeDiffsInto).
						arena.Sessions = append(arena.Sessions, SessionDiffSpan{
							SessionID:    ss.sessionID,
							EnterStart:   enterStart,
							EnterEnd:     enterStart,
							StayStart:    stayStart,
							StayEnd:      stayStart,
							ExitStart:    exitStart,
							ExitEnd:      exitStart,
							StayedDirect: ss.knownSlots,
						})
					}
					continue
				}
			}
		}

		enterR := ss.foi.Radius
		margin := ss.foi.Margin
		exitR := enterR + margin
		enterR2 := enterR * enterR
		exitR2 := exitR * exitR
		gen := m.nextGen2()
		visitedGen := gen + 1
		candGen = m.candGen
		for _, ks := range ss.knownSlots {
			candGen[ks] = gen
		}

		watchBand := margin * 0.5
		outerSlack := margin
		exitOuterR := exitR - outerSlack
		exitOuterR2 := exitOuterR * exitOuterR
		enterOuterR := enterR + outerSlack
		enterOuterR2 := enterOuterR * enterOuterR
		nWatch := 0
		enteredBuf = enteredBuf[:0]

		minCX := fastFloor((fx - exitR) * invCell)
		maxCX := fastFloor((fx + exitR) * invCell)
		minCY := fastFloor((fy - exitR) * invCell)
		maxCY := fastFloor((fy + exitR) * invCell)

		if overflowEmpty && denseW > 0 {
			if minCX < dMinX {
				minCX = dMinX
			}
			if maxCX > dMaxX {
				maxCX = dMaxX
			}
			if minCY < dMinY {
				minCY = dMinY
			}
			if maxCY > dMaxY {
				maxCY = dMaxY
			}
			for gy := minCY; gy <= maxCY; gy++ {
				row := denseCells[(gy-dMinY)*denseW:]
				for gx := minCX; gx <= maxCX; gx++ {
					entries := row[gx-dMinX]
					for _, e := range entries {
						egs := &gSlots[e.slot]
						dx := egs.x - fx
						dy := egs.y - fy
						d2 := dx*dx + dy*dy
						if d2 > exitR2 {
							continue
						}
						ms := e.mSlot
						cg := candGen[ms]
						if cg == gen {
							candGen[ms] = visitedGen
							if needIDs {
								arena.StayedSlots = append(arena.StayedSlots, ms)
								arena.Stayed = append(arena.Stayed, gMeta[e.slot].id)
							}
							if d2 > exitOuterR2 {
								s := exitR - math.Sqrt(d2)
								if s < watchBand && nWatch < certMaxWatch {
									ss.certWatch[nWatch] = certWatchEntry{id: gMeta[e.slot].id, gSlot: e.slot, known: true}
									nWatch++
								} else if s < outerSlack {
									outerSlack = s
									exitOuterR = exitR - outerSlack
									exitOuterR2 = exitOuterR * exitOuterR
									enterOuterR = enterR + outerSlack
									enterOuterR2 = enterOuterR * enterOuterR
								}
							}
						} else if d2 <= enterR2 && cg != visitedGen {
							candGen[ms] = visitedGen
							id := gMeta[e.slot].id
							arena.Entered = append(arena.Entered, id)
							enteredBuf = append(enteredBuf, knownEntry{slot: ms, id: id})
						} else if cg != visitedGen && d2 < enterOuterR2 {
							s := math.Sqrt(d2) - enterR
							if s < watchBand && nWatch < certMaxWatch {
								ss.certWatch[nWatch] = certWatchEntry{id: gMeta[e.slot].id, gSlot: e.slot, known: false}
								nWatch++
							} else if s < outerSlack {
								outerSlack = s
								exitOuterR = exitR - outerSlack
								exitOuterR2 = exitOuterR * exitOuterR
								enterOuterR = enterR + outerSlack
								enterOuterR2 = enterOuterR * enterOuterR
							}
						}
					}
				}
			}
		} else {
			for gy := minCY; gy <= maxCY; gy++ {
				for gx := minCX; gx <= maxCX; gx++ {
					var entries []gridCellEntry
					if grid.inDense(gx, gy) {
						entries = denseCells[grid.denseOffset(gx, gy)]
					} else {
						entries = grid.overflow[packCellKey(gx, gy)]
					}
					for _, e := range entries {
						egs := &gSlots[e.slot]
						dx := egs.x - fx
						dy := egs.y - fy
						d2 := dx*dx + dy*dy
						if d2 > exitR2 {
							continue
						}
						ms := e.mSlot
						cg := candGen[ms]
						if cg == gen {
							candGen[ms] = visitedGen
							if needIDs {
								arena.StayedSlots = append(arena.StayedSlots, ms)
								arena.Stayed = append(arena.Stayed, gMeta[e.slot].id)
							}
							if d2 > exitOuterR2 {
								s := exitR - math.Sqrt(d2)
								if s < watchBand && nWatch < certMaxWatch {
									ss.certWatch[nWatch] = certWatchEntry{id: gMeta[e.slot].id, gSlot: e.slot, known: true}
									nWatch++
								} else if s < outerSlack {
									outerSlack = s
									exitOuterR = exitR - outerSlack
									exitOuterR2 = exitOuterR * exitOuterR
									enterOuterR = enterR + outerSlack
									enterOuterR2 = enterOuterR * enterOuterR
								}
							}
						} else if d2 <= enterR2 && cg != visitedGen {
							candGen[ms] = visitedGen
							id := gMeta[e.slot].id
							arena.Entered = append(arena.Entered, id)
							enteredBuf = append(enteredBuf, knownEntry{slot: ms, id: id})
						} else if cg != visitedGen && d2 < enterOuterR2 {
							s := math.Sqrt(d2) - enterR
							if s < watchBand && nWatch < certMaxWatch {
								ss.certWatch[nWatch] = certWatchEntry{id: gMeta[e.slot].id, gSlot: e.slot, known: false}
								nWatch++
							} else if s < outerSlack {
								outerSlack = s
								exitOuterR = exitR - outerSlack
								exitOuterR2 = exitOuterR * exitOuterR
								enterOuterR = enterR + outerSlack
								enterOuterR2 = enterOuterR * enterOuterR
							}
						}
					}
				}
			}
		}

		knownSlots := ss.knownSlots
		for i := len(knownSlots) - 1; i >= 0; i-- {
			if candGen[knownSlots[i]] != visitedGen {
				arena.Exited = append(arena.Exited, ss.knownList[i].id)
				m.removeKnownAtIndex(ss, i)
				knownSlots = ss.knownSlots
			}
		}
		stayedCount := len(ss.knownSlots)
		for _, ne := range enteredBuf {
			m.addKnown(ss, ne.slot, ne.id)
		}

		ss.certValid = outerSlack > 1e-6
		ss.certWatchCount = uint8(nWatch)
		ss.certFOI = ss.foi
		ss.certAnchorX = fx
		ss.certAnchorY = fy
		ss.certDisp0 = cumDisp
		ss.certEventSeq = curEventSeq
		ss.certOuterSlack = outerSlack

		if needIDs {
			arena.Sessions = append(arena.Sessions, SessionDiffSpan{
				SessionID:  ss.sessionID,
				EnterStart: enterStart,
				EnterEnd:   int32(len(arena.Entered)),
				StayStart:  stayStart,
				StayEnd:    int32(len(arena.StayedSlots)),
				ExitStart:  exitStart,
				ExitEnd:    int32(len(arena.Exited)),
			})
		} else {
			arena.Sessions = append(arena.Sessions, SessionDiffSpan{
				SessionID:    ss.sessionID,
				EnterStart:   enterStart,
				EnterEnd:     int32(len(arena.Entered)),
				StayStart:    stayStart,
				StayEnd:      stayStart,
				ExitStart:    exitStart,
				ExitEnd:      int32(len(arena.Exited)),
				StayedDirect: ss.knownSlots[:stayedCount],
			})
		}
	}
	m.enteredSlotsBuf = enteredBuf[:0]
}

func (m *Manager) computeSessionDiff(
	ss *sessionState,
	spaced bool,
	allow func(sessionID, entityID int64) bool,
	emitEnter func(int64),
	emitStay func(uint32, int64),
	emitExit func(int64),
	outSpace *registry.SpaceID,
) {
	ss.certValid = false
	sessionID := ss.sessionID
	foi := ss.foi
	grid, globals := m.grid, m.globals
	var space registry.SpaceID
	if spaced {
		space = m.sessionSpace[sessionID]
		if anchorSpace, ok := m.anchorSpace(foi.EntityID); ok {
			space = anchorSpace
			ss.space = space
			m.setSessionSpace(sessionID, space)
		}
		*outSpace = space
		grid, globals = m.gridIn(space), m.globalsIn(space)
	}

	var (
		fx, fy   float64
		anchorOK bool
	)
	if grid != nil {
		if anchorSlot, ok := m.slotByID[foi.EntityID]; ok {
			es := &m.entSlots[anchorSlot]
			if !es.global && es.space == space {
				gs := &grid.slots[es.gridSlot]
				fx, fy = gs.x, gs.y
				anchorOK = true
			}
		}
	}

	if !anchorOK {
		m.freeze(ss)
		// Anchor is missing or global: no spatial diff, globals only.
		for i := len(ss.knownList) - 1; i >= 0; i-- {
			entry := ss.knownList[i]
			es := &m.entSlots[entry.slot]
			if !es.alive || (spaced && es.space != space) {
				emitExit(entry.id)
				m.removeKnownAtIndex(ss, i)
			}
		}
		m.appendGlobalsFiltered(ss, globals, allow, emitEnter, emitStay, emitExit)
		return
	}

	exitR := foi.Radius + foi.Margin
	enterR2 := foi.Radius * foi.Radius
	exitR2 := exitR * exitR
	gen := m.nextGen()
	candGen := m.candGen

	minCX := int(math.Floor((fx - exitR) * grid.invCellSize))
	maxCX := int(math.Floor((fx + exitR) * grid.invCellSize))
	minCY := int(math.Floor((fy - exitR) * grid.invCellSize))
	maxCY := int(math.Floor((fy + exitR) * grid.invCellSize))

	gSlots := grid.slots
	gMeta := grid.meta
	scanCell := func(entries []gridCellEntry) {
		for _, e := range entries {
			egs := &gSlots[e.slot]
			dx := egs.x - fx
			dy := egs.y - fy
			d2 := dx*dx + dy*dy
			if d2 > exitR2 {
				continue
			}
			ms := e.mSlot
			candGen[ms] = gen
			id := gMeta[e.slot].id
			if ss.hasBit(ms) {
				if allow == nil || allow(sessionID, id) {
					emitStay(ms, id)
				} else {
					emitExit(id)
					m.removeKnownBySlot(ss, ms)
				}
			} else if d2 <= enterR2 {
				if allow == nil || allow(sessionID, id) {
					emitEnter(id)
					m.addKnown(ss, ms, id)
				}
			}
		}
	}

	if len(grid.overflow) == 0 {
		if grid.denseW > 0 {
			dMinX, dMaxX := grid.denseMinX, grid.denseMinX+grid.denseW-1
			dMinY, dMaxY := grid.denseMinY, grid.denseMinY+grid.denseH-1
			if minCX < dMinX {
				minCX = dMinX
			}
			if maxCX > dMaxX {
				maxCX = dMaxX
			}
			if minCY < dMinY {
				minCY = dMinY
			}
			if maxCY > dMaxY {
				maxCY = dMaxY
			}
			for gy := minCY; gy <= maxCY; gy++ {
				row := grid.denseCells[(gy-dMinY)*grid.denseW:]
				for gx := minCX; gx <= maxCX; gx++ {
					scanCell(row[gx-dMinX])
				}
			}
		}
	} else {
		for gy := minCY; gy <= maxCY; gy++ {
			for gx := minCX; gx <= maxCX; gx++ {
				if grid.inDense(gx, gy) {
					scanCell(grid.denseCells[grid.denseOffset(gx, gy)])
				} else {
					scanCell(grid.overflow[packCellKey(gx, gy)])
				}
			}
		}
	}

	for i := len(ss.knownList) - 1; i >= 0; i-- {
		entry := ss.knownList[i]
		if _, isGlobal := globals[entry.id]; isGlobal {
			continue
		}
		if candGen[entry.slot] != gen {
			emitExit(entry.id)
			m.removeKnownAtIndex(ss, i)
		}
	}

	m.appendGlobalsFiltered(ss, globals, allow, emitEnter, emitStay, emitExit)
}

func (m *Manager) appendGlobalsFiltered(
	ss *sessionState,
	globals map[int64]uint32,
	allow func(sessionID, entityID int64) bool,
	emitEnter func(int64),
	emitStay func(uint32, int64),
	emitExit func(int64),
) {
	sessionID := ss.sessionID
	for id, slot := range globals {
		if allow != nil && !allow(sessionID, id) {
			if ss.hasBit(slot) {
				emitExit(id)
				m.removeKnownBySlot(ss, slot)
			}
			continue
		}
		if ss.hasBit(slot) {
			emitStay(slot, id)
		} else {
			emitEnter(id)
			m.addKnown(ss, slot, id)
		}
	}

	if len(m.removedGlobals) > 0 && m.retiredSlotByID != nil {
		for id := range m.removedGlobals {
			if slot, ok := m.retiredSlotByID[id]; ok && ss.hasBit(slot) {
				emitExit(id)
				m.removeKnownBySlot(ss, slot)
			}
		}
	}
}

// IsGlobal reports whether the given entity ID is flagged as global in any space.
func (m *Manager) IsGlobal(entityID int64) bool {
	slot, ok := m.slotByID[entityID]
	if !ok {
		return false
	}
	return m.entSlots[slot].global
}
