package golem

import (
	"fmt"
)

// avatarSpawnPending marks a session slot reserved while SpawnAvatar is creating
// the entity / FOI. Entity IDs from the server counter are always positive.
const avatarSpawnPending int64 = -1

// AvatarOptions configures spawning or binding an avatar. Space must match an existing entity.
type AvatarOptions struct {
	// FOIRadius is the interest radius centred on the avatar entity.
	// When > 0, SpawnAvatar assigns FOI (requires CellSize > 0). When 0, no FOI
	// is assigned. Negative values are rejected.
	FOIRadius float64
	// FOIMargin is the hysteresis margin passed to AssignFOI when FOIRadius > 0.
	FOIMargin float64
	// Space is the space the avatar is created in. The zero value is space 0.
	Space SpaceID
}

// SpawnAvatar registers e as sess's avatar: CreateEntityIn(opts.Space, e, sess.ID), optional FOI
// when opts.FOIRadius > 0, and session↔entity avatar indexes.
//
// Duplicate calls for a session that already has a live avatar return an error;
// a prior avatar is not replaced. Partial failures roll back the entity, its
// registered colliders, FOI, and any reserved index slot where possible.
// Colliders are removed before OnRemove. FOI updates go through AssignFOI /
// RemoveFOI (interestMu); avatar indexes use avatarMu. Lock order when both are
// needed: interestMu before avatarMu.
func (s *Server) SpawnAvatar(sess *Session, e Entity, opts AvatarOptions) error {
	if sess == nil {
		return fmt.Errorf("golem: SpawnAvatar requires a non-nil session")
	}
	if err := s.checkFOI(opts.FOIRadius, opts.FOIMargin); err != nil {
		return err
	}
	if opts.FOIRadius < 0 {
		return fmt.Errorf("golem: SpawnAvatar FOIRadius must be >= 0")
	}

	if s.Partitioned() {
		if r := s.worker.localSessions[sess.ID]; r != nil && r.move != nil {
			return ErrWorkerBusy
		}
	}
	if err := s.reserveAvatarSlot(sess.ID); err != nil {
		return err
	}

	if err := s.CreateEntityIn(opts.Space, e, sess.ID); err != nil {
		s.releaseAvatarReservation(sess.ID)
		return err
	}
	entityID := e.EntityID()

	foiAssigned := false
	if opts.FOIRadius > 0 {
		if s.interest == nil {
			s.DeleteEntity(entityID)
			s.releaseAvatarReservation(sess.ID)
			return fmt.Errorf("golem: SpawnAvatar with FOIRadius > 0 requires interest management (CellSize > 0)")
		}
		s.AssignFOI(sess.ID, entityID, opts.FOIRadius, opts.FOIMargin)
		foiAssigned = true
	}

	if err := s.commitAvatar(sess.ID, entityID); err != nil {
		if foiAssigned {
			s.removeFOI(sess.ID, false)
		}
		s.DeleteEntity(entityID)
		s.releaseAvatarReservation(sess.ID)
		return err
	}
	return nil
}

// Avatar returns the avatar entity bound to sessionID, if any and still registered.
func (s *Server) Avatar(sessionID int64) (Entity, bool) {
	s.avatarMu.Lock()
	entityID, ok := s.sessionAvatar[sessionID]
	s.avatarMu.Unlock()
	if !ok || entityID == avatarSpawnPending {
		return nil, false
	}
	return s.reg.Get(entityID)
}

// AvatarOf returns the avatar for sessionID asserted to type T.
// Returns false when there is no avatar or the live entity is not of type T.
func AvatarOf[T Entity](s *Server, sessionID int64) (T, bool) {
	var zero T
	e, ok := s.Avatar(sessionID)
	if !ok {
		return zero, false
	}
	typed, ok := e.(T)
	if !ok {
		return zero, false
	}
	return typed, true
}

// reserveAvatarSlot claims sessionID in the avatar index, rejecting a live avatar
// or an in-progress SpawnAvatar. Stale indexes (entity already gone) are cleared.
func (s *Server) reserveAvatarSlot(sessionID int64) error {
	for {
		s.avatarMu.Lock()
		existingID, ok := s.sessionAvatar[sessionID]
		if !ok {
			s.sessionAvatar[sessionID] = avatarSpawnPending
			s.avatarMu.Unlock()
			return nil
		}
		if existingID == avatarSpawnPending {
			s.avatarMu.Unlock()
			return fmt.Errorf("golem: session %d avatar spawn already in progress", sessionID)
		}
		s.avatarMu.Unlock()

		if _, alive := s.reg.Get(existingID); alive {
			return fmt.Errorf("golem: session %d already has avatar entity %d", sessionID, existingID)
		}

		// Clear stale mapping, then retry (another SpawnAvatar may have won).
		s.avatarMu.Lock()
		if id, still := s.sessionAvatar[sessionID]; still && id == existingID {
			s.unlinkAvatarLocked(sessionID, existingID)
		}
		s.avatarMu.Unlock()
	}
}

// releaseAvatarReservation clears a pending spawn reservation for sessionID.
func (s *Server) releaseAvatarReservation(sessionID int64) {
	s.avatarMu.Lock()
	defer s.avatarMu.Unlock()
	if id, ok := s.sessionAvatar[sessionID]; ok && id == avatarSpawnPending {
		delete(s.sessionAvatar, sessionID)
	}
}

// commitAvatar binds sessionID to entityID after a successful spawn. The
// avatar may move the session to its space, so the session then holds its
// server events until that transition is queued.
func (s *Server) commitAvatar(sessionID, entityID int64) error {
	if err := s.bindAvatar(sessionID, entityID); err != nil {
		return err
	}
	// The new avatar decides the session's space; forget the last one's.
	s.interestMu.Lock()
	delete(s.sessionSpaceKept, sessionID)
	pending := s.switchPendingLocked(sessionID)
	s.interestMu.Unlock()
	if pending {
		s.holdSessionEvents(sessionID)
	}
	return nil
}

// bindAvatar records the avatar indexes of a pending reservation.
func (s *Server) bindAvatar(sessionID, entityID int64) error {
	s.avatarMu.Lock()
	defer s.avatarMu.Unlock()
	id, ok := s.sessionAvatar[sessionID]
	if !ok || id != avatarSpawnPending {
		return fmt.Errorf("golem: session %d avatar reservation lost", sessionID)
	}
	if other, taken := s.avatarSession[entityID]; taken && other != sessionID {
		return fmt.Errorf("golem: entity %d is already the avatar for session %d", entityID, other)
	}
	s.sessionAvatar[sessionID] = entityID
	s.avatarSession[entityID] = sessionID
	return nil
}

// clearAvatarByEntity removes avatar index entries for entityID in O(1), for
// an avatar that is about to be deleted. Safe under concurrent SpawnAvatar /
// Avatar / disconnect; does not touch the registry. The session stays in the
// avatar's last space (sessionSpaceKept) unless it has an explicit space, so
// the death of an avatar does not move its player; when the explicit space
// differs, the session holds its server events until that transition is
// queued. That last space is where the avatar is now, also when it moved
// since the last replication pass: a session whose FOI is anchored on the
// avatar gets the interest manager's missing-anchor space updated too, so
// both replication modes agree. (An FOI anchored on another entity keeps the
// space of the last pass when that entity is deleted.) Call while the entity
// is still registered and without interestMu.
func (s *Server) clearAvatarByEntity(entityID int64) {
	s.avatarMu.Lock()
	_, ok := s.avatarSession[entityID]
	s.avatarMu.Unlock()
	if !ok {
		return
	}
	space, _ := s.reg.PublishedSpace(entityID)
	// Unlink and remember the space under interestMu, so no reader of the
	// session's space sees one without the other.
	s.interestMu.Lock()
	s.avatarMu.Lock()
	sessionID, ok := s.avatarSession[entityID]
	if ok {
		s.unlinkAvatarLocked(sessionID, entityID)
	}
	s.avatarMu.Unlock()
	pending := false
	if ok {
		_, closed := s.closedSessions[sessionID]
		if space != 0 && !closed {
			s.sessionSpaceKept[sessionID] = space
		} else {
			delete(s.sessionSpaceKept, sessionID)
		}
		// With an FOI anchored on the avatar, the interest manager supplies
		// the space while the anchor is missing. It only knows the space of
		// the last replication pass, which is stale when the avatar moved
		// since, so tell it where the avatar was when it went.
		if s.interest != nil && !closed {
			if foi, anchored := s.interest.SessionFOI(sessionID); anchored && foi.EntityID == entityID {
				s.interest.SetSessionSpace(sessionID, space)
			}
		}
		pending = s.switchPendingLocked(sessionID)
	}
	s.interestMu.Unlock()
	if pending {
		s.holdSessionEvents(sessionID)
	}
}

// takeAvatarBySession removes and returns the avatar entity ID for sessionID.
func (s *Server) takeAvatarBySession(sessionID int64) (entityID int64, ok bool) {
	s.avatarMu.Lock()
	defer s.avatarMu.Unlock()
	entityID, ok = s.sessionAvatar[sessionID]
	if !ok || entityID == avatarSpawnPending {
		return 0, false
	}
	s.unlinkAvatarLocked(sessionID, entityID)
	return entityID, true
}

// unlinkAvatarLocked removes only matching live indexes. Caller holds avatarMu;
// pending reservations are owned by reserve/releaseAvatarReservation.
func (s *Server) unlinkAvatarLocked(sessionID, entityID int64) {
	if entityID == avatarSpawnPending {
		return
	}
	if id, ok := s.sessionAvatar[sessionID]; ok && id == entityID {
		delete(s.sessionAvatar, sessionID)
		delete(s.retainedAvatar, sessionID)
	}
	if sid, ok := s.avatarSession[entityID]; ok && sid == sessionID {
		delete(s.avatarSession, entityID)
	}
}

// cleanupAvatarOnDisconnect runs after the user OnDisconnect hook: RemoveFOI,
// then retain a bound avatar or delete a spawned one (including a replacement
// spawned inside the callback) and clear indexes. Lock order: interestMu
// before avatarMu. Does not hold
// either mutex across registry hooks.
func (s *Server) cleanupAvatarOnDisconnect(sessionID int64) {
	if s.interest != nil {
		s.removeFOI(sessionID, false)
	}

	s.interestMu.Lock()
	s.avatarMu.Lock()
	retained := s.retainedAvatar[sessionID]
	entityID := s.sessionAvatar[sessionID]
	if entityID > 0 {
		s.unlinkAvatarLocked(sessionID, entityID)
		if retained {
			s.releaseAvatarOwnerLocked(sessionID, entityID)
		}
	}
	s.avatarMu.Unlock()
	s.interestMu.Unlock()
	if entityID > 0 && !retained {
		// Canonical teardown also removes provider colliders before OnRemove.
		s.DeleteEntity(entityID)
	}
}
