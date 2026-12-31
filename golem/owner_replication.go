package golem

import (
	"fmt"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

type recipientView bool

const (
	authoritativeView recipientView = false
	publicView        recipientView = true
)

type fullFrameCache struct {
	slab          *tickSlab
	authoritative map[int64][]byte
	public        map[int64][]byte
}

func (s *Server) viewForSession(sessionID int64, e Entity) recipientView {
	return recipientView(entityIsOwnerScoped(e) && !s.sessionOwnsEntity(sessionID, e.EntityID()))
}

func fullUpdateForView(e Entity, view recipientView) ([]byte, error) {
	if view == publicView {
		_, ok := e.(registry.OwnerScopedEntity)
		if !ok {
			return nil, fmt.Errorf("missing OwnerScopedEntity")
		}
		return registry.ReplicationFull(e, true)
	}
	return registry.ReplicationFull(e, false)
}

type fullAppender interface {
	Golem_DirectFlushSelf() any
	Golem_AppendFullUpdate([]byte, bool) []byte
}

func (s *Server) encodeFullFrame(e Entity, view recipientView, slab *tickSlab) ([]byte, error) {
	if slab != nil {
		if a, ok := e.(fullAppender); ok && a.Golem_DirectFlushSelf() == any(e) {
			start := len(slab.buf)
			slab.buf = a.Golem_AppendFullUpdate(append(slab.buf, 0, 0), bool(view))
			return slab.finishEntity(start), nil
		}
	}
	raw, err := fullUpdateForView(e, view)
	if err != nil {
		return nil, err
	}
	return s.listener.Wrap(raw), nil
}

// wrappedFullForView caches only immutable bytes, with separate maps for each view.
// Serialization errors retain caller-specific context at the call site.
func (s *Server) wrappedFullForView(e Entity, view recipientView, cache *fullFrameCache) ([]byte, error) {
	frames := cache.authoritative
	if view == publicView {
		frames = cache.public
	}
	if frame, ok := frames[e.EntityID()]; ok {
		return frame, nil
	}
	frame, err := s.encodeFullFrame(e, view, cache.slab)
	if err != nil {
		return nil, err
	}
	frames[e.EntityID()] = frame
	return frame, nil
}

// wrappedFullForRecipient is wrappedFullForView for one recipient session. An
// authoritative frame of an owner-scoped entity is returned only while the
// session still owns the entity after the frame was serialized; otherwise the
// public frame is returned (with publicView). Server.SetOwner changes the
// registry owner before it bumps the state revision, so owner-view bytes that
// carry the bumped revision always fail this re-check, while bytes serialized
// before the bump carry an older revision that the following public refresh
// supersedes on the client. Authoritative bytes that fail the re-check are not
// cached.
func (s *Server) wrappedFullForRecipient(e Entity, sessionID int64, view recipientView, cache *fullFrameCache) ([]byte, recipientView, error) {
	if view == publicView || !entityIsOwnerScoped(e) {
		frame, err := s.wrappedFullForView(e, view, cache)
		return frame, view, err
	}
	id := e.EntityID()
	frame, hit := cache.authoritative[id]
	if !hit {
		var err error
		frame, err = s.encodeFullFrame(e, authoritativeView, cache.slab)
		if err != nil {
			return nil, view, err
		}
	}
	if !s.sessionOwnsEntity(sessionID, id) {
		// Ownership moved after the view was chosen.
		frame, err := s.wrappedFullForView(e, publicView, cache)
		return frame, publicView, err
	}
	if !hit {
		cache.authoritative[id] = frame
	}
	return frame, authoritativeView, nil
}

// ownershipRefresh tracks a coalesced confidentiality transition for one entity
// until the next replication pass. clearOwner is the pre-change owner that may
// still hold private client state; newOwner is the final owner after coalescing.
type ownershipRefresh struct {
	clearOwner int64
	newOwner   int64
}

// sessionOwnsEntity reports whether sessionID is the current owner of entityID.
func (s *Server) sessionOwnsEntity(sessionID, entityID int64) bool {
	ownerSID, owned := s.reg.Owner(entityID)
	return owned && ownerSID == sessionID
}

// entityIsOwnerScoped reports whether e implements OwnerScopedEntity.
func entityIsOwnerScoped(e Entity) bool {
	_, ok := e.(registry.OwnerScopedEntity)
	return ok
}

// hasOwnerScopedEntities reports whether any live entity needs recipient-specific
// public payloads.
func hasOwnerScopedEntities(live []Entity) bool {
	for _, e := range live {
		if entityIsOwnerScoped(e) {
			return true
		}
	}
	return false
}

// queueOwnershipRefreshLocked records a SetOwner confidentiality transition.
// Caller must hold interestMu. Same-tick A→…→A cancels the pending refresh so
// intermediate owners never receive private state and A is not cleared.
func (s *Server) queueOwnershipRefreshLocked(entityID, oldOwner, newOwner int64) {
	if oldOwner == newOwner {
		return
	}
	if s.ownershipRefresh == nil {
		s.ownershipRefresh = make(map[int64]ownershipRefresh)
	}
	pending, ok := s.ownershipRefresh[entityID]
	if !ok {
		pending.clearOwner = oldOwner
	}
	pending.newOwner = newOwner
	if pending.clearOwner == pending.newOwner {
		delete(s.ownershipRefresh, entityID)
		return
	}
	s.ownershipRefresh[entityID] = pending
}

// snapshotOwnershipRefreshLocked copies and clears the pending ownership
// refresh queue. Caller must hold interestMu.
func (s *Server) snapshotOwnershipRefreshLocked() map[int64]ownershipRefresh {
	if len(s.ownershipRefresh) == 0 {
		return nil
	}
	out := s.ownershipRefresh
	s.ownershipRefresh = make(map[int64]ownershipRefresh)
	return out
}

// hasPendingOwnershipRefreshLocked reports whether any ownership refresh is
// queued. Caller must hold interestMu.
func (s *Server) hasPendingOwnershipRefreshLocked() bool {
	return len(s.ownershipRefresh) > 0
}

// fullUpdateForSession returns authoritative FullUpdate for the owner (and for
// entities without owner-only vars), or PublicFullUpdate for non-owners. Like
// wrappedFullForRecipient it re-checks ownership after serializing the owner
// view and falls back to the public view when the session lost the entity
// meanwhile.
func (s *Server) fullUpdateForSession(e Entity, sessionID int64) ([]byte, error) {
	view := s.viewForSession(sessionID, e)
	raw, err := fullUpdateForView(e, view)
	if err != nil || view == publicView || !entityIsOwnerScoped(e) || s.sessionOwnsEntity(sessionID, e.EntityID()) {
		return raw, err
	}
	return fullUpdateForView(e, publicView)
}

// eventualChangeForSession adapts an authoritative eventual change for a
// recipient. ok is false when a non-owner public mask is empty (send nothing).
func (s *Server) eventualChangeForSession(sessionID int64, ch eventualStateChange) (eventualStateChange, bool) {
	e, ok := s.reg.Get(ch.id)
	if !ok {
		return ch, true
	}
	if s.viewForSession(sessionID, e) == authoritativeView {
		return ch, true
	}
	if r, ok := e.(*replica); ok && r.suppressPublic {
		return eventualStateChange{}, false
	}
	if ch.full {
		return eventualStateChange{id: ch.id, full: true, public: true}, true
	}
	scoped := e.(registry.OwnerScopedEntity)
	pubMask := scoped.PublicReplicationMask(ch.mask)
	if pubMask == 0 {
		return eventualStateChange{}, false
	}
	return eventualStateChange{id: ch.id, mask: pubMask, public: true}, true
}

// streamDeltaForSession returns the wrapped stream delta for sessionID.
// ok is false when nothing should be sent (empty public mask).
func (s *Server) streamDeltaForSession(sessionID, entityID int64, authDelta []byte, authCache, publicCache map[int64][]byte) ([]byte, bool, error) {
	e, ok := s.reg.Get(entityID)
	if !ok {
		return nil, false, nil
	}
	if s.viewForSession(sessionID, e) == authoritativeView {
		if authDelta == nil {
			return nil, false, nil
		}
		if wrapped, hit := authCache[entityID]; hit {
			return wrapped, true, nil
		}
		wrapped := s.listener.Wrap(authDelta)
		authCache[entityID] = wrapped
		return wrapped, true, nil
	}
	if wrapped, ok := publicCache[entityID]; ok {
		if wrapped == nil {
			return nil, false, nil
		}
		return wrapped, true, nil
	}
	if r, ok := e.(*replica); ok {
		if r.suppressPublic {
			publicCache[entityID] = nil
			return nil, false, nil
		}
		if r.incremental {
			wrapped := s.listener.Wrap(r.sample.publicDelta)
			publicCache[entityID] = wrapped
			return wrapped, true, nil
		}
	}
	scoped := e.(registry.OwnerScopedEntity)
	deltaEnt, ok := e.(registry.ReplicationDeltaEntity)
	if !ok {
		raw, err := fullUpdateForView(e, publicView)
		if err != nil {
			return nil, false, fmt.Errorf("public full for entity %d: %w", entityID, err)
		}
		wrapped := s.listener.Wrap(raw)
		publicCache[entityID] = wrapped
		return wrapped, true, nil
	}
	lastMask := deltaEnt.LastFlushMask()
	pubMask := scoped.PublicReplicationMask(lastMask)
	if pubMask == 0 {
		publicCache[entityID] = nil
		return nil, false, nil
	}
	if pubMask == lastMask && authDelta != nil {
		wrapped, hit := authCache[entityID]
		if !hit {
			wrapped = s.listener.Wrap(authDelta)
			authCache[entityID] = wrapped
		}
		publicCache[entityID] = wrapped
		return wrapped, true, nil
	}
	raw, err := registry.MovementDelta(e, deltaEnt, pubMask)
	if err != nil {
		return nil, false, fmt.Errorf("public delta for entity %d: %w", entityID, err)
	}
	if raw == nil {
		publicCache[entityID] = nil
		return nil, false, nil
	}
	wrapped := s.listener.Wrap(raw)
	publicCache[entityID] = wrapped
	return wrapped, true, nil
}

// wrappedFullForSession returns a wrapped full-state frame for sessionID,
// caching authoritative and public variants separately. The owner view is
// re-checked after serialization (wrappedFullForRecipient).
func (s *Server) wrappedFullForSession(
	sessionID, entityID int64,
	spawnData map[int64][]byte,
	authCache, publicCache map[int64][]byte,
) ([]byte, bool, error) {
	return s.movementFull(sessionID, entityID, spawnData, authCache, publicCache, nil, false)
}

func (s *Server) movementFull(sessionID, entityID int64, spawnData, authCache, publicCache map[int64][]byte, slab *tickSlab, retained bool) ([]byte, bool, error) {
	e, ok := s.reg.Get(entityID)
	if !ok {
		return nil, false, nil
	}
	if s.interest != nil {
		c := s.movementCursor(e)
		if c.reset != 0 || s.movementViews[sessionID][entityID].reset != 0 {
			s.movementDeliveries = append(s.movementDeliveries, movementDelivery{sessionID, entityID, c})
			if retained && s.missedMovementReset(sessionID, entityID, c) {
				// Never strip timing in a shared frame or skip the owner recheck.
				raw, err := s.fullUpdateForSession(e, sessionID)
				if err != nil {
					return nil, false, err
				}
				return s.listener.Wrap(snapBaseline(raw)), true, nil
			}
			if retained && c.reset != 0 && s.config.SendMovementSamples && s.Partitioned() &&
				s.movementViews[sessionID][entityID] == c {
				raw, err := s.continuedMovementFull(e, sessionID, c.reset)
				if err != nil {
					return nil, false, err
				}
				if raw != nil {
					return s.listener.Wrap(raw), true, nil
				}
			}
		}
	}
	view := s.viewForSession(sessionID, e)
	cache := fullFrameCache{authoritative: authCache, public: publicCache, slab: slab}
	if view == authoritativeView {
		if _, hit := authCache[entityID]; !hit {
			if raw, ok := spawnData[entityID]; ok {
				authCache[entityID] = s.listener.Wrap(raw)
			}
		}
	}
	frame, view, err := s.wrappedFullForRecipient(e, sessionID, view, &cache)
	if err != nil {
		if view == publicView {
			return nil, false, fmt.Errorf("public full update for entity %d: %w", entityID, err)
		}
		return nil, false, fmt.Errorf("full update for entity %d: %w", entityID, err)
	}
	return frame, true, nil
}

// A retained viewer that already snapped must still receive the full handoff
// state. Keep its timed variant out of the caches shared with other viewers.
func (s *Server) continuedMovementFull(e Entity, sid int64, reset uint64) ([]byte, error) {
	if r, ok := e.(*replica); ok {
		v := r.timed
		if v == nil {
			return nil, nil
		}
		if v.owner == sid && s.sessionOwnsEntity(sid, v.ID) {
			return v.full, nil
		}
		return v.State, nil
	}

	// A physical landing can reach the source before the destination's
	// spawn flush. Fence the original time against concurrent pose changes.
	p, ok := e.(interface {
		movementProjector
		registry.StateRevisioner
	})
	if !ok || !movementSnap(e) {
		return nil, nil
	}
	for range registry.MovementEncodeAttempts {
		rev := p.StateRevision()
		_, serial, tick, pending := p.Golem_MovementProjection()
		if pending || serial != reset || tick == 0 {
			return nil, nil
		}
		raw, err := s.fullUpdateForSession(e, sid)
		if err != nil || len(raw) == 0 {
			return raw, err
		}
		if p.StateRevision() == rev {
			return registry.AppendMovement(raw[:len(raw):len(raw)], tick, 0), nil
		}
	}
	return nil, fmt.Errorf("entity %d changed during all %d movement handoff attempts", e.EntityID(), registry.MovementEncodeAttempts)
}

// appendOwnershipRefreshFrames appends public/auth full-state frames for a
// coalesced ownership transition when the recipient still knows the entity.
// Only stayed recipients are refreshed: entered already got the correct
// owner/public full state, and exited receive EntityRemoved instead. The
// grant goes to the new owner only while it still owns the entity.
func (s *Server) appendOwnershipRefreshFrames(
	sessionID int64,
	pending map[int64]ownershipRefresh,
	stayed []int64,
	authCache, publicCache map[int64][]byte,
	streamFrames [][]byte,
) ([][]byte, error) {
	if len(pending) == 0 {
		return streamFrames, nil
	}
	stayedSet := int64Set(stayed)
	for entityID, ref := range pending {
		if _, ok := stayedSet[entityID]; !ok {
			continue
		}
		e, ok := s.reg.Get(entityID)
		if !ok {
			continue
		}
		if !entityIsOwnerScoped(e) {
			continue
		}
		cache := fullFrameCache{authoritative: authCache, public: publicCache}
		if ref.clearOwner == sessionID {
			if t := s.eventualTrackers[sessionID]; t != nil {
				t.refreshEntity(entityID)
			}
			frame, err := s.wrappedFullForView(e, publicView, &cache)
			if err != nil {
				return streamFrames, fmt.Errorf("ownership clear public full for entity %d: %w", entityID, err)
			}
			streamFrames = append(streamFrames, frame)
		}
		// The grant follows the current owner, not the snapshot: ownership may
		// have moved on off the tick goroutine since the refresh was taken, and
		// that later change queued its own refresh for the next pass.
		if ref.newOwner == sessionID && ref.newOwner != 0 && s.sessionOwnsEntity(sessionID, entityID) {
			if t := s.eventualTrackers[sessionID]; t != nil {
				t.refreshEntity(entityID)
			}
			frame, _, err := s.wrappedFullForRecipient(e, sessionID, authoritativeView, &cache)
			if err != nil {
				return streamFrames, fmt.Errorf("ownership grant full for entity %d: %w", entityID, err)
			}
			streamFrames = append(streamFrames, frame)
		}
	}
	return streamFrames, nil
}

func int64Set(ids []int64) map[int64]struct{} {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}

// sessionKnowsEntityLocked reports whether sessionID currently knows entityID.
// Caller must hold interestMu.
func (s *Server) sessionKnowsEntityLocked(sessionID, entityID int64) bool {
	if s.interest != nil {
		return s.interest.SessionKnows(sessionID, entityID)
	}
	known := s.broadcastKnown[sessionID]
	if known == nil {
		return false
	}
	_, ok := known[entityID]
	return ok
}

// sessionKnowsEntity reports whether sessionID currently knows entityID.
func (s *Server) sessionKnowsEntity(sessionID, entityID int64) bool {
	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	return s.sessionKnowsEntityLocked(sessionID, entityID)
}
