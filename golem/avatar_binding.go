package golem

import (
	"errors"
	"fmt"
	"math"
)

// BindAvatar grants control of an existing local entity on the session's tick.
// A disconnect releases control without deleting the entity. A positive
// radius assigns an interest view. Use TakeOverAvatar to replace a live binding.
func (s *Server) BindAvatar(sessionID, entityID int64, opts AvatarOptions) error {
	return s.changeAvatar(0, sessionID, entityID, opts)
}

// TakeOverAvatar transfers a live binding directly from the expected session
// to the new one on the owning tick. The old connection remains open without
// its avatar view. The entity keeps its original disconnect policy.
func (s *Server) TakeOverAvatar(previousSessionID, newSessionID, entityID int64, opts AvatarOptions) error {
	if previousSessionID <= 0 || previousSessionID == newSessionID {
		return errors.New("golem: invalid previous avatar session")
	}
	return s.changeAvatar(previousSessionID, newSessionID, entityID, opts)
}

func (s *Server) activeLocalSession(sid int64) bool {
	if !s.Partitioned() {
		return s.listener.SessionActive(sid)
	}
	r := s.worker.localSessions[sid]
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.owner == s.worker && r.move == nil && !r.closed && !r.session.IsClosing()
}

func (s *Server) changeAvatar(old, sid, id int64, opts AvatarOptions) error {
	if s.worker == nil {
		return ErrPartitioned
	}
	if s.transferring {
		return ErrWorkerBusy
	}
	if sid <= 0 || !s.activeLocalSession(sid) {
		return fmt.Errorf("golem: session %d is not connected here", sid)
	}
	if err := s.checkFOI(opts.FOIRadius, opts.FOIMargin); err != nil {
		return err
	}
	if !(opts.FOIRadius >= 0 && opts.FOIMargin >= 0) || math.IsInf(opts.FOIRadius+opts.FOIMargin, 0) || (opts.FOIRadius > 0 && s.interest == nil) {
		return errors.New("golem: invalid avatar field of interest")
	}
	s.interestMu.Lock()
	space, published := s.reg.PublishedSpace(id)
	if !published || space != opts.Space || s.Partitioned() && s.gateway.authority(id).worker != s.worker {
		s.interestMu.Unlock()
		return fmt.Errorf("%w: avatar %d in Space %d", ErrAuthority, id, opts.Space)
	}
	s.avatarMu.Lock()
	if s.sessionAvatar[sid] != 0 || s.avatarSession[id] != old || old != 0 && s.sessionAvatar[old] != id {
		s.avatarMu.Unlock()
		s.interestMu.Unlock()
		return errors.New("golem: conflicting or stale avatar binding")
	}
	owner, _ := s.reg.Owner(id)
	if owner != old && !(old == 0 && owner == sid) || !s.setOwnerLocked(id, sid) {
		s.avatarMu.Unlock()
		s.interestMu.Unlock()
		return fmt.Errorf("%w: conflicting owner for avatar %d", ErrAuthority, id)
	}
	retained := old == 0 || s.retainedAvatar[old]
	if old != 0 {
		s.unlinkAvatarLocked(old, id)
	}
	s.avatarSession[id] = sid
	s.sessionAvatar[sid] = id
	if retained {
		s.retainedAvatar[sid] = true
	}
	s.avatarMu.Unlock()
	if old != 0 {
		s.retireAvatarViewLocked(old)
	}
	delete(s.sessionSpaceKept, sid)
	if opts.FOIRadius > 0 {
		s.interest.AssignFOI(sid, id, opts.FOIRadius, opts.FOIMargin)
		s.interest.SetSessionSpace(sid, space)
	}
	s.finishAvatarChange(old, sid)
	return nil
}

// UnbindAvatar removes the avatar and its view on the owning tick, keeping
// the entity alive. A separate ownership grant made via SetOwner survives.
func (s *Server) UnbindAvatar(sid int64) error {
	if s.worker == nil {
		return ErrPartitioned
	}
	if s.transferring {
		return ErrWorkerBusy
	}
	s.interestMu.Lock()
	s.avatarMu.Lock()
	id := s.sessionAvatar[sid]
	if id <= 0 {
		s.avatarMu.Unlock()
		s.interestMu.Unlock()
		return fmt.Errorf("golem: no avatar for session %d", sid)
	}
	s.unlinkAvatarLocked(sid, id)
	s.releaseAvatarOwnerLocked(sid, id)
	s.avatarMu.Unlock()
	s.retireAvatarViewLocked(sid)
	s.finishAvatarChange(sid, 0)
	return nil
}

func (s *Server) releaseAvatarOwnerLocked(sid, id int64) {
	if owner, ok := s.reg.Owner(id); ok && owner == sid {
		s.setOwnerLocked(id, 0)
	}
}

func (s *Server) retireAvatarViewLocked(sid int64) {
	if s.interest == nil {
		return
	}
	known := s.interest.RemoveFOI(sid)
	if s.Partitioned() {
		prior := s.worker.restoreKnown[sid]
		s.worker.removeAudience(sid, known, prior)
		delete(s.worker.restoreKnown, sid)
	}
	if len(known) > 0 {
		s.keepFOIOrphansLocked(sid, known)
	}
	if len(s.foiOrphanKnown[sid]) > 0 {
		s.exitAvatarView[sid] = true
	}
}

func (s *Server) finishAvatarChange(old, sid int64) {
	holdOld := old != 0 && s.switchPendingLocked(old)
	holdNew := sid != 0 && s.switchPendingLocked(sid)
	s.interestMu.Unlock()
	if holdOld {
		s.holdSessionEvents(old)
	}
	if holdNew {
		s.holdSessionEvents(sid)
	}
}
