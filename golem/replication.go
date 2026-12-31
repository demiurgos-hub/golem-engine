package golem

import (
	"fmt"

	"github.com/demiurgos-hub/golem-engine/golem/interest"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// replicationScratch holds lookup maps reused by filtered broadcast and interest ticks.
// The cached payload fragments are immutable inputs; only the maps are reset
// between ticks. SendBatch copies the outer slice, so descriptors can be reused,
// but the frame bytes must remain immutable after enqueueing.
type replicationScratch struct {
	spawnData          map[int64][]byte
	deltaData          map[int64][]byte
	removalData        [][]byte // callback payloads in flush order, including repeated IDs
	wrappedDeltas      map[int64][]byte
	wrappedRemovals    map[int64][]byte
	wrappedFull        map[int64][]byte // authoritative full frames
	wrappedPublicFull  map[int64][]byte // public/redacted full frames
	wrappedPublicDelta map[int64][]byte // public/redacted stream deltas (nil value = skip)
	eventualChanges    map[int64]eventualStateChange
	eventualFrames     map[int64]eventualPreparedFrame
	eventualDirty      []eventualStateChange
	eventualPrepared   []eventualPreparedFrame
	streamFrames       [][]byte                // reused per-session stream batch builder
	spaced             []registry.SpacedEntity // live entities with spaces (filtered broadcast); emptied by releaseSpaced
}

// releaseSpaced drops the entity pointers the filtered broadcast pass left in
// spaced, keeping its capacity, so deleted entities are not retained between
// passes.
func (s *replicationScratch) releaseSpaced() {
	clear(s.spaced)
	s.spaced = s.spaced[:0]
}

func (s *replicationScratch) init() {
	if s.spawnData == nil {
		s.spawnData = make(map[int64][]byte)
		s.deltaData = make(map[int64][]byte)
		s.wrappedDeltas = make(map[int64][]byte)
		s.wrappedRemovals = make(map[int64][]byte)
		s.wrappedFull = make(map[int64][]byte)
		s.wrappedPublicFull = make(map[int64][]byte)
		s.wrappedPublicDelta = make(map[int64][]byte)
		s.eventualChanges = make(map[int64]eventualStateChange)
		s.eventualFrames = make(map[int64]eventualPreparedFrame)
	}
}

// Drop cached frames when the pass ends, even if the next pass uses a different lane.
func (s *replicationScratch) reset() {
	if len(s.spawnData) > 0 {
		clear(s.spawnData)
	}
	if len(s.deltaData) > 0 {
		clear(s.deltaData)
	}
	if len(s.removalData) > 0 {
		clear(s.removalData)
		s.removalData = s.removalData[:0]
	}
	if len(s.wrappedDeltas) > 0 {
		clear(s.wrappedDeltas)
	}
	if len(s.wrappedRemovals) > 0 {
		clear(s.wrappedRemovals)
	}
	if len(s.wrappedFull) > 0 {
		clear(s.wrappedFull)
	}
	if len(s.wrappedPublicFull) > 0 {
		clear(s.wrappedPublicFull)
	}
	if len(s.wrappedPublicDelta) > 0 {
		clear(s.wrappedPublicDelta)
	}
	if len(s.eventualChanges) > 0 {
		clear(s.eventualChanges)
	}
	if len(s.eventualFrames) > 0 {
		clear(s.eventualFrames)
	}
}

// replicationTick borrows scratch for one synchronous tick. Cached payload bytes
// are immutable; clearing maps never mutates frames queued to the listener.
type replicationTick struct {
	slab *tickSlab
	*replicationScratch
	ownerScopedDeltas bool
	eventualCache     *eventualStateTickCache
	// entityResyncs holds the pass's EntityResync requests per session; a
	// session in a space transition consumes its own without an answer.
	entityResyncs map[int64]map[int64]struct{}
}

// Leave space for the removal frames. A callback can retain this list across ticks.
func newUpdateBatch(result registry.FlushResult) [][]byte {
	updates := make([][]byte, 0, len(result.Spawns)+len(result.Deltas)+len(result.Removals))
	updates = append(updates, result.Spawns...)
	return append(updates, result.Deltas...)
}

func (s *Server) publishFilteredUpdates(result registry.FlushResult) {
	if s.onUpdates == nil {
		return
	}
	s.publishUpdates(append(newUpdateBatch(result), s.replicationScratch.removalData...))
}

// A client exiting a view knows the first incarnation removed since the
// previous flush. OnUpdates still sees every deletion in registry order.
func (s *Server) prepareRemovals(result *registry.FlushResult, slab *tickSlab) error {
	scratch := &s.replicationScratch
	for i, id := range result.Removals {
		data, err := s.serializeRemoval(id, result.RemovalRevisions[i], removalDeleted)
		if err != nil {
			return err
		}
		if s.onUpdates != nil {
			scratch.removalData = append(scratch.removalData, data)
		}
		if _, exists := scratch.wrappedRemovals[id]; exists {
			continue
		}
		if slab != nil {
			start := len(slab.buf)
			slab.buf = appendServerMessage(slab.buf, serverMessageEntityField, data)
			scratch.wrappedRemovals[id] = slab.buf[start:]
		} else {
			scratch.wrappedRemovals[id] = s.listener.Wrap(data)
		}
	}
	if s.usesDatagramStateUpdates() {
		s.clearEventualEntities(result.Removals)
	}
	return nil
}

func (s *Server) publishUpdates(updates [][]byte) {
	if len(updates) == 0 {
		return
	}
	for i, data := range updates {
		updates[i] = data[:len(data):len(data)]
	}
	s.onUpdates(updates)
}

func (s *Server) prepareReplicationTick(result registry.FlushResult) (*replicationTick, error) {
	scratch := &s.replicationScratch
	scratch.init()

	spawnData := scratch.spawnData
	wrappedFull := scratch.wrappedFull
	for i, id := range result.SpawnIDs {
		data := result.Spawns[i]
		spawnData[id] = data
		wrapped := s.listener.Wrap(data)
		wrappedFull[id] = wrapped
	}

	deltaData := scratch.deltaData
	eventualChanges := scratch.eventualChanges
	ownerScopedDeltas := false
	for i, id := range result.DeltaIDs {
		data := result.Deltas[i]
		deltaData[id] = data
		if e, ok := s.reg.Get(id); ok && entityIsOwnerScoped(e) {
			ownerScopedDeltas = true
		}
		if s.usesDatagramStateUpdates() {
			eventualChanges[id] = s.eventualChangeForDelta(id)
		}
	}
	if len(result.Removals) > 0 {
		if err := s.prepareRemovals(&result, nil); err != nil {
			return nil, err
		}
	}

	cache := (*eventualStateTickCache)(nil)
	if s.usesDatagramStateUpdates() {
		s.eventualCache.reset()
		cache = &s.eventualCache
	}
	return &replicationTick{replicationScratch: scratch, ownerScopedDeltas: ownerScopedDeltas, eventualCache: cache}, nil
}

func (s *Server) prepareEventualFrames(tick *replicationTick, sessionIDs []int64) error {
	if s.hasDatagramStateSessions(sessionIDs) && !tick.ownerScopedDeltas {
		for id, ch := range tick.eventualChanges {
			frame, err := s.eventualPreparedFrameForChange(ch)
			if err != nil {
				return err
			}
			tick.eventualFrames[id] = frame
		}
	}
	return nil
}

type replicationScope string

const (
	replicationVisibility replicationScope = "visibility"
	replicationFOI        replicationScope = "FOI"
)

// deliverReplicationDiff reports a disconnected send separately from preparation
// errors, so caller-owned known-set cleanup cannot swallow serializer failures.
// A plan with a transition delivers the space transition instead (its carried
// and entered full states also answer the session's EntityResync requests); a
// gated plan sends this session's incremental deltas on the ordered stream.
// Exits of RemoveFOI orphans use plan.orphanRevisions.
func (s *Server) deliverReplicationDiff(sessionID int64, transport golemnet.Transport, diff interest.Diff, tick *replicationTick, ownershipPending map[int64]ownershipRefresh, scope replicationScope, plan sessionSpacePlan) (eventualStateSendStats, bool, error) {
	if plan.transition != 0 {
		return s.deliverSpaceTransition(sessionID, transport, diff, tick, plan, scope)
	}
	var stats eventualStateSendStats
	scratch := tick.replicationScratch
	spawnData, deltaData := scratch.spawnData, scratch.deltaData
	wrappedFull, wrappedPublicFull := scratch.wrappedFull, scratch.wrappedPublicFull
	wrappedDeltas, wrappedPublicDelta := scratch.wrappedDeltas, scratch.wrappedPublicDelta
	eventualChanges, eventualFrames := scratch.eventualChanges, scratch.eventualFrames
	ownerScopedDeltas := tick.ownerScopedDeltas
	datagramCapable := s.usesDatagramStateUpdates() && transport == golemnet.TransportWebTransport
	sessionDatagrams := datagramCapable && !plan.gated
	var tracker *eventualStateTracker
	if datagramCapable {
		tracker = s.eventualTracker(sessionID)
	}
	var streamReplicas replicaStreamBatch
	var (
		streamFrames         = scratch.streamFrames[:0]
		eventualDirty        = scratch.eventualDirty[:0]
		eventualDirectFrames = scratch.eventualPrepared[:0]
	)
	defer func() {
		clear(streamFrames)
		clear(eventualDirectFrames)
		scratch.streamFrames = streamFrames[:0]
		scratch.eventualDirty = eventualDirty[:0]
		scratch.eventualPrepared = eventualDirectFrames[:0]
	}()

	for _, id := range diff.Entered {
		if datagramCapable {
			if _, retained := plan.orphanRevisions[id]; retained {
				tracker.refreshEntity(id)
			} else {
				tracker.clearEntity(id)
			}
		}
		_, retained := plan.orphanRevisions[id]
		data, ok, err := s.movementFull(sessionID, id, spawnData, wrappedFull, wrappedPublicFull, nil, retained)
		if err != nil {
			return stats, false, fmt.Errorf("full update for entity %d entering %s: %w", id, scope, err)
		}
		if !ok {
			continue
		}
		streamFrames = append(streamFrames, data)
		streamReplicas.record(s, id, replicaInitial, len(data))
	}

	for _, id := range diff.Stayed {
		if authDelta, ok := deltaData[id]; ok {
			if sessionDatagrams {
				if ch, ok := eventualChanges[id]; ok {
					sch, send := s.eventualChangeForSession(sessionID, ch)
					if send {
						eventualDirty = append(eventualDirty, sch)
						if !sch.public && !ownerScopedDeltas {
							if prepared, ok := eventualFrames[id]; ok {
								eventualDirectFrames = append(eventualDirectFrames, prepared)
							}
						}
					}
				}
			} else {
				data, send, err := s.streamDeltaForSession(sessionID, id, authDelta, wrappedDeltas, wrappedPublicDelta)
				if err != nil {
					return stats, false, err
				}
				if send {
					streamFrames = append(streamFrames, data)
					streamReplicas.record(s, id, 0, len(data))
					if datagramCapable {
						if ch, ok := eventualChanges[id]; ok {
							if sch, ok := s.eventualChangeForSession(sessionID, ch); ok {
								s.eventualTracker(sessionID).markGated(sch)
							}
						}
					}
				}
			}
		}
		if len(spawnData) > 0 {
			if _, ok := spawnData[id]; ok {
				if datagramCapable {
					tracker.refreshEntity(id)
				}
				data, ok, err := s.movementFull(sessionID, id, spawnData, wrappedFull, wrappedPublicFull, nil, true)
				if err != nil {
					return stats, false, err
				}
				if ok {
					streamFrames = append(streamFrames, data)
					streamReplicas.record(s, id, replicaAuthority, len(data))
				}
			}
		}
	}
	for _, id := range diff.Exited {
		if datagramCapable {
			s.clearEventualEntity(sessionID, id)
		}
		data, err := s.wrappedExitWithFallback(tick, id, scope, plan.orphanRevisions)
		if err != nil {
			return stats, false, err
		}
		streamFrames = append(streamFrames, data)
	}

	var err error
	streamFrames, err = s.appendOwnershipRefreshFrames(sessionID, ownershipPending, diff.Stayed, wrappedFull, wrappedPublicFull, streamFrames)
	if err != nil {
		return stats, false, err
	}
	if datagramCapable {
		streamFrames, err = s.appendEntityResyncFrames(sessionID, tick.entityResyncs[sessionID], diff.Stayed, tick, streamFrames, &streamReplicas)
		if err != nil {
			return stats, false, err
		}
	}

	if len(streamFrames) > 0 {
		sent, err := s.sendReplicationStream(sessionID, transport, streamFrames, countAfterSend)
		if err != nil {
			if isDisconnectedSessionSend(err) {
				return stats, true, nil
			}
			return stats, false, err
		}
		stats.add(sent)
		if len(diff.Entered) != 0 {
			s.audienceSpawnsQueued(sessionID)
		}
		streamReplicas.commit(s)
	}
	if sessionDatagrams {
		sent, err := s.sendSessionEventualState(sessionID, eventualDirty, eventualDirectFrames, tick.eventualCache)
		if err == nil {
			err = tracker.sendRefreshMarker(&sent)
		}
		if err != nil {
			// Broadcast historically absorbs disconnected eventual sends; interest
			// propagates errors that survive the eventual sender's own handling.
			if scope == replicationVisibility && isDisconnectedSessionSend(err) {
				return stats, true, nil
			}
			return stats, false, err
		}
		stats.add(sent)
	}
	return stats, false, nil
}

type removalReason uint8

const (
	removalDeleted removalReason = iota
	removalVisibilityExit
	removalFOIExit
)

func (s *Server) serializeRemoval(id int64, revision uint64, reason removalReason) ([]byte, error) {
	action, diagnostic := "removed", "removal"
	switch reason {
	case removalVisibilityExit:
		action, diagnostic = "exited visibility", "visibility exit"
	case removalFOIExit:
		action, diagnostic = "exited FOI", "FOI exit"
	}
	if s.removalSerializer == nil {
		return nil, fmt.Errorf("entity %d %s but no RemovalSerializer configured", id, action)
	}
	data, err := s.removalSerializer(id, revision)
	if err != nil {
		return nil, fmt.Errorf("serializing %s for entity %d: %w", diagnostic, id, err)
	}
	return data, nil
}

func (s *Server) wrappedExit(tick *replicationTick, id int64, scope replicationScope) ([]byte, error) {
	if data, ok := tick.wrappedRemovals[id]; ok {
		return data, nil
	}
	// Visibility exits do not advance revisions: re-entry may have the same state.
	revision := s.reg.ExitRevision(id)
	if tick.slab != nil && s.removalAppender != nil {
		slab := tick.slab
		start := len(slab.buf)
		slab.buf = s.removalAppender(append(slab.buf, 0, 0), id, revision)
		wrapped := slab.finishEntity(start)
		tick.wrappedRemovals[id] = wrapped
		return wrapped, nil
	}
	reason := removalVisibilityExit
	if scope == replicationFOI {
		reason = removalFOIExit
	}
	data, err := s.serializeRemoval(id, revision, reason)
	if err != nil {
		return nil, err
	}
	wrapped := s.listener.Wrap(data)
	tick.wrappedRemovals[id] = wrapped
	return wrapped, nil
}

type streamCountOrder uint8

const (
	countBeforeSend streamCountOrder = iota
	countAfterSend
)

// sendReplicationStream preserves the caller's validation/counting order.
// These are submission counts; physical-success accounting belongs to net.
func (s *Server) sendReplicationStream(sessionID int64, transport golemnet.Transport, frames [][]byte, order streamCountOrder) (eventualStateSendStats, error) {
	var stats eventualStateSendStats
	var count int
	if order == countBeforeSend {
		var err error
		count, err = golemnet.ReliableStreamWriteChunkCount(transport, frames)
		if err != nil {
			return stats, err
		}
	}
	if err := s.listener.SendReplicationBatch(sessionID, frames); err != nil {
		return stats, err
	}
	if order == countAfterSend {
		count, _ = golemnet.ReliableStreamWriteChunkCount(transport, frames)
	}
	stats.streamBatchedFrames = len(frames)
	stats.streamWireMsgs = count
	return stats, nil
}

func (stats *eventualStateSendStats) add(other eventualStateSendStats) {
	stats.streamBatchedFrames += other.streamBatchedFrames
	stats.streamWireMsgs += other.streamWireMsgs
	stats.datagramBatchedFrames += other.datagramBatchedFrames
	stats.datagramWirePayloads += other.datagramWirePayloads
}
