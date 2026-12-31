package golem

import "github.com/demiurgos-hub/golem-engine/golem/interest"

type sessionView struct {
	sid         int64
	retire, has bool
	foi         interest.FOI
	groups      []string
	known       map[int64]struct{}
	revisions   map[int64]uint64
	movement    movementView
	tracker     *eventualStateTracker
	route       *sessionRoute
}

func (src *Worker) detachSession(sid int64) *sessionView {
	src.interestMu.Lock()
	retire := src.exitAvatarView[sid]
	delete(src.exitAvatarView, sid)
	foi, has := src.interest.SessionFOI(sid)
	known := src.interest.RemoveFOI(sid)
	// A second move can precede the destination's first grid pass. In
	// that case the Manager is still empty and the original known IDs
	// and revision floors are already detached from the previous Worker.
	previous, inTransit := src.restoreKnown[sid]
	delete(src.restoreKnown, sid)
	groups := src.visibility.SessionGroups(sid)
	src.visibility.RemoveSession(sid)
	revisions := src.foiOrphanKnown[sid]
	delete(src.foiOrphanKnown, sid)
	// A removed view can outlive its FOI. Resolve it here while the old
	// registry still knows the entity or its first pending deletion.
	for id, rev := range revisions {
		if rev == 0 {
			revisions[id] = src.reg.ExitRevision(id)
		}
	}
	if revisions == nil && has {
		revisions = make(map[int64]uint64, len(known))
	}
	if inTransit {
		known = previous
	} else {
		for eid := range known {
			if _, recorded := revisions[eid]; !recorded {
				revisions[eid] = src.reg.ExitRevision(eid)
			}
		}
	}
	src.interestMu.Unlock()
	tracker := src.eventualTrackers[sid]
	if tracker != nil {
		delete(src.eventualTrackers, sid)
		delete(src.eventualDirtyTrackers, sid)
		tracker.srv = nil
	}
	r := src.localSessions[sid]
	if r != nil {
		r.broadcast = &src.transitBroadcast
		r.broadcast.Store(sid, struct{}{})
		src.unroute(sid)
	}
	movement := src.movementViews[sid]
	delete(src.movementViews, sid)
	return &sessionView{sid, retire, has, foi, groups, known, revisions, movement, tracker, r}
}
func (w *Worker) installSession(v *sessionView) {
	sid, has, retire, groups, foi, known, revisions := v.sid, v.has, v.retire, v.groups, v.foi, v.known, v.revisions
	w.interestMu.Lock()
	if retire {
		w.exitAvatarView[sid] = true
	}
	for _, group := range groups {
		w.visibility.JoinGroup(sid, group)
	}
	if has {
		w.interest.AssignFOI(sid, foi.EntityID, foi.Radius, foi.Margin)
		w.restoreKnown[sid] = known
	}
	if revisions != nil {
		w.foiOrphanKnown[sid] = revisions
	}
	w.interestMu.Unlock()
	if v.movement != nil {
		if w.movementViews == nil {
			w.movementViews = make(map[int64]movementView)
		}
		w.movementViews[sid] = v.movement
	}
	if t := v.tracker; t != nil {
		if w.eventualTrackers == nil {
			w.eventualTrackers = make(map[int64]*eventualStateTracker)
		}
		w.eventualTrackers[sid] = t
		t.srv = w.Server
		t.syncDirtyRegistration()
	}
	if v.route != nil {
		w.routeSession(v.route)
	}
}
