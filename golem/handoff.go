package golem

import (
	"cmp"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"sync/atomic"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// ErrAuthority reports a stale or non-local entity operation.
var ErrAuthority = errors.New("golem: entity is no longer authoritative here")

// ErrWorkerBusy reports bounded queue exhaustion or an outstanding handoff.
var ErrWorkerBusy = errors.New("golem: Worker busy")

// TeleportTarget uses XY for 2D and XYZ for 3D. A zero rotation preserves
// the current anchor rotation. Placement defaults to zero penetration.
type TeleportTarget struct {
	Position  p.Vec3
	Rotation  p.Quat
	Placement PhysicsPlacementPolicy
}

type handoff struct {
	id         int64
	source     *Worker
	component  authorityComponent
	target     *TeleportTarget
	result     chan error
	tickResult *teleportResult
	start      time.Time
	canceled   atomic.Bool // source deleted a member and owns completion
	retry      transferRetry
}

func (h *handoff) complete(err error) {
	if h.tickResult != nil {
		h.queueTeleportResult(err)
		return
	}
	if h.result != nil {
		h.result <- err
		close(h.result)
		h.result = nil
	}
}

func targetPoint(e Entity, t TeleportTarget) Point {
	if _, ok := e.(registry.Spatial3DEntity); ok {
		return Point{float64(t.Position.X), float64(t.Position.Z)}
	}
	return Point{float64(t.Position.X), float64(t.Position.Y)}
}

// Teleport moves a lead and its complete authority group on the authoritative
// Worker tick. Placement and admission must succeed for every member. Read
// the single completion asynchronously. Never wait from a tick callback.
// The destination retries between ticks. Repeated contention can delay its
// next tick by up to two periods (capped at 100 ms) per priority attempt.
func (w *Worker) Teleport(id int64, t TeleportTarget) <-chan error {
	result := make(chan error, 1)
	h := &handoff{id: id, source: w, target: &t, result: result, start: time.Now()}
	if err := w.requestTeleport(h); err != nil {
		h.complete(err)
	}
	return result
}

func (w *Worker) requestTeleport(h *handoff) error {
	w.lifeMu.Lock()
	stopped := w.life == lifecycleStopped || w.life == lifecycleStopping
	w.lifeMu.Unlock()
	if stopped {
		return ErrServerNotRunning
	}
	if w.transferring || w.outgoing[h.id] != nil {
		return ErrWorkerBusy
	}
	t := h.target
	if !t.Position.Valid() || !p.Finite(t.Placement.MaxPenetration) || t.Placement.MaxPenetration < 0 || t.Rotation != (p.Quat{}) && !t.Rotation.Valid() {
		return p.ErrInvalid
	}
	e, ok := w.Get(h.id)
	if !ok {
		return ErrAuthority
	}
	dest, valid := w.partition.Locate(targetPoint(e, *t))
	if !valid {
		return p.ErrInvalid
	}
	if err := h.resolve(); err != nil {
		return err
	}
	for _, m := range h.component.members {
		entity, _ := w.Get(m.id)
		if _, spatial := entity.(registry.Spatial3DEntity); spatial {
			if _, ok := entity.(registry.Position3DWriter); !ok {
				return p.ErrUnsupported
			}
		} else if _, ok := entity.(PositionWriter); !ok {
			return p.ErrUnsupported
		}
	}
	if h.tickResult != nil {
		h.tickResult.lifetime = w.messageAuthority(h.id).lifetime
	}
	if dest == w.id {
		if h.tickResult != nil {
			if w.outgoing == nil {
				w.outgoing = make(map[int64]*handoff)
			}
			for _, m := range h.component.members {
				w.outgoing[m.id] = h
			}
			h.queueTeleportResult(nil)
			return nil
		}
		h.complete(w.adopt(h))
		return nil
	}
	return h.offer(dest)
}

func setTarget(e Entity, t TeleportTarget) {
	if v, ok := e.(registry.Position3DWriter); ok {
		v.SetPosition3D(t.Position.X, t.Position.Y, t.Position.Z)
	} else {
		e.(PositionWriter).SetPosition(t.Position.X, t.Position.Y)
	}
}

func (w *Worker) offerCrossing(id int64, to WorkerID) {
	if group := w.groups[id]; group != nil && group.lead != id {
		return
	}
	h := &handoff{id: id, source: w, start: time.Now()}
	if err := h.resolve(); err != nil {
		// Fixed fixtures and followers stay with their lead by design.
		if err != ErrAuthorityGroup && err != ErrWorkerBusy {
			h.reject(to, err)
		}
		return
	}
	_ = h.offer(to)
}

func (h *handoff) reject(to WorkerID, err error) {
	w := h.source
	reason := fmt.Sprintf("entity %d to Worker %d: %v", h.id, to, err)
	if last := w.counters.reason.Load(); last == nil || *last != reason {
		w.counters.reason.Store(&reason)
	}
	w.counters.rejected.Add(1)
	if now := time.Now(); !now.Before(w.nextRejectLog) {
		w.nextRejectLog = now.Add(time.Second)
		log.Printf("golem: Worker %d rejected handoff of %s", w.id, reason)
	}
}

func (h *handoff) resolve() error {
	c, err := h.source.resolveGroup(h.id, nil)
	if err != nil {
		return err
	}
	if c.anchored || c.lead != h.id {
		return ErrAuthorityGroup
	}
	for _, m := range c.members {
		if h.source.outgoing[m.id] != nil {
			return ErrWorkerBusy
		}
	}
	h.component = c
	return nil
}

func (h *handoff) offer(to WorkerID) error {
	src := h.source
	// The receiver cannot examine the source's reservations until it claims
	// the source slot. One queue admission reserves the entire component.
	select {
	case src.gateway.workers[to].transfers <- h:
		for _, m := range h.component.members {
			src.outgoing[m.id] = h
		}
		return nil
	default:
		h.reject(to, ErrWorkerBusy)
		return ErrWorkerBusy
	}
}

func (h *handoff) release() {
	for _, m := range h.component.members {
		if h.source.outgoing[m.id] == h {
			delete(h.source.outgoing, m.id)
		}
	}
}

func (w *Worker) acceptPending() {
	w.acceptHandoffs(false)
	w.finishTransferTurn()
}

func (w *Worker) removePendingHandoff(h *handoff) {
	delete(w.pending, h)
	w.counters.waiting.Store(int64(len(w.pending)))
}

func (w *Worker) acceptHandoffs(onTick bool) {
	if len(w.pending) == 0 {
		return
	}
	start := time.Now()
	defer func() {
		elapsed := time.Since(start)
		w.handoffStats.Batches++
		w.handoffStats.Processing += elapsed
		w.handoffStats.MaxProcessing = max(w.handoffStats.MaxProcessing, elapsed)
	}()
	var batch []*handoff
	for h := range w.pending {
		// The source can cancel while every destination tick overlaps it.
		// Dropping the queue entry needs no access to its reservations.
		if h.canceled.Load() {
			w.removePendingHandoff(h)
			continue
		}
		if (h.tickResult != nil) == onTick {
			if batch == nil {
				batch = make([]*handoff, 0, len(w.pending))
			}
			batch = append(batch, h)
		}
	}
	slices.SortFunc(batch, func(a, b *handoff) int {
		if a.source.id != b.source.id {
			return cmp.Compare(a.source.id, b.source.id)
		}
		return cmp.Compare(a.id, b.id)
	})
	phase := betweenTicks
	if onTick {
		phase = tickTeleport
	}
	for len(batch) != 0 {
		src := batch[0].source
		n := 1
		for n < len(batch) && batch[n].source == src {
			n++
		}
		w.acceptFrom(src, batch[:n], phase)
		batch = batch[n:]
	}
}

func (w *Worker) acceptFrom(src *Worker, batch []*handoff, phase transferPhase) {
	// Reuse the consumed prefix. A slow completion must not consume the
	// source's entire grace period before its other offers have been tried.
	landed := batch[:0]
	onTick := phase == tickTeleport
	for _, h := range batch {
		if !src.gate.TryLock() {
			// A previous landing callback may have overlapped the deletion
			// of a follower. The lead's lifetime alone cannot detect that.
			if h.canceled.Load() {
				w.removePendingHandoff(h)
				continue
			}
			// This is a scheduling hint only. The authoritative cut check
			// below still runs under both gates, including after a wait.
			c := w.gateway.snapshots.active.Load()
			if c != nil && (c.progress[w.id].Load() == snapshotFrozen) != (c.progress[src.id].Load() == snapshotFrozen) {
				if onTick {
					w.deferredSlot(src)
				}
				w.counters.retries.Add(1)
				continue
			}
			if !w.waitForTransfer(src, &h.retry, phase) {
				if onTick && !h.canceled.Load() && w.gateway.authority(h.id).lifetime == h.tickResult.lifetime {
					w.missedSlot(src)
				}
				w.counters.retries.Add(1)
				continue
			}
		}
		// Both gates are held. Crossing the capture boundary would omit or
		// duplicate the entire group. Leave the offer and its reservations intact.
		if c := w.gateway.snapshots.active.Load(); c != nil && src.outgoing[h.id] == h && c.parts[w.id].captured != c.parts[src.id].captured {
			if onTick {
				w.deferredSlot(src)
			}
			src.gate.Unlock()
			w.counters.retries.Add(1)
			continue
		}
		w.removePendingHandoff(h)
		if src.outgoing[h.id] == h {
			err := w.adopt(h)
			// A rejected callback retains its source reservation until the
			// source can run the callback on its own tick.
			if h.tickResult == nil || err == nil {
				h.release()
			}
			if err != nil {
				h.reject(w.id, err)
				// A rejected ordinary crossing can leave even a lone avatar
				// beyond its region for many retries.
				if h.target == nil && !h.component.grouped() {
					if e, ok := src.Get(h.id); ok {
						src.footprint.include(h.id, entityPoint(e))
						src.publishFootprint()
					}
				}
			} else {
				w.takeMovedMessages(src, h.component.members)
				src.counters.transfers.Add(1)
				elapsed := int64(time.Since(h.start))
				src.handoffStats.Completed++
				src.handoffStats.Latency += time.Duration(elapsed)
				src.handoffStats.MaxLatency = max(src.handoffStats.MaxLatency, time.Duration(elapsed))
				src.counters.latency.Store(elapsed)
				src.counters.longest.Store(max(elapsed, src.counters.longest.Load()))
			}
			if h.tickResult != nil && err == nil {
				if e := w.teleportEntity(h); e != nil {
					src.teleportCount--
					landed = append(landed, h)
					src.gate.Unlock()
					continue
				}
				// Arrival hooks can delete the lead before adoption returns.
				err = ErrAuthority
			}
			h.complete(err)
		}
		src.gate.Unlock()
	}
	for _, h := range landed {
		// Earlier arrivals or completions can delete a later lead and
		// immediately reuse its ID on this same destination tick.
		if e := w.teleportEntity(h); e != nil {
			h.tickResult.done(w, e, nil)
		} else {
			h.tickResult.done(w, nil, ErrAuthority)
		}
	}
}

func mustAdopt(err error) {
	if err != nil {
		panic(err)
	}
}

// AdmitTransfer installs the destination's terrain/streaming coverage check.
// It runs once per proposed member on the destination tick before any mutation.
// The check must not change the entities or their services.
func (w *Worker) AdmitTransfer(fn func(int64, Point) error) { w.admission = fn }

func (w *Worker) moveSession(src *Worker, id int64) {
	src.avatarMu.Lock()
	sid, ok := src.avatarSession[id]
	retained := src.retainedAvatar[sid]
	if ok {
		src.unlinkAvatarLocked(sid, id)
	}
	src.avatarMu.Unlock()
	if !ok {
		return
	}
	w.avatarMu.Lock()
	w.sessionAvatar[sid] = id
	w.avatarSession[id] = sid
	if retained {
		w.retainedAvatar[sid] = true
	}
	w.avatarMu.Unlock()
	w.transferSession(src, sid)
}

func (w *Worker) transferSession(src *Worker, sid int64) {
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
	if t := src.eventualTrackers[sid]; t != nil {
		delete(src.eventualTrackers, sid)
		delete(src.eventualDirtyTrackers, sid)
		if w.eventualTrackers == nil {
			w.eventualTrackers = make(map[int64]*eventualStateTracker)
		}
		w.eventualTrackers[sid] = t
		t.srv = w.Server
		t.syncDirtyRegistration()
	}
	if r := src.localSessions[sid]; r != nil {
		src.unroute(sid)
		w.routeSession(r)
	}
}

// onlyWorkerArrivals is called with interestMu held. Ordinary RemoveFOI
// orphans still need the general reconciliation path.
func (s *Server) onlyWorkerArrivals() bool {
	if !s.Partitioned() || len(s.worker.restoreKnown) == 0 ||
		len(s.worker.restoreKnown) != len(s.foiOrphanKnown) {
		return false
	}
	for sid := range s.foiOrphanKnown {
		if _, ok := s.worker.restoreKnown[sid]; !ok {
			return false
		}
	}
	return true
}

// appendArrivalLocked builds the reliable refresh from the complete decision.
// With a missing FOI anchor frozen local members are absent from Stayed.
func (s *Server) appendArrivalLocked(dst []int64, sid int64) ([]int64, map[int64]struct{}) {
	known := s.interest.Known(sid)
	start := len(dst)
	for id := range known {
		dst = append(dst, id)
	}
	slices.Sort(dst[start:])
	return dst, known
}

// reconcileArrivalsLocked refreshes just the transferred sessions. Their
// restored known sets already contributed to hysteresis in ComputeDiffsInto.
// On the datagram lane, the resulting enters and exits also retire any
// pre-handoff loss and in-flight state superseded by this reliable refresh.
func (s *Server) reconcileArrivalsLocked() map[int64]map[int64]uint64 {
	a := &s.diffArena
	revisions := make(map[int64]map[int64]uint64, len(s.worker.restoreKnown))
	for sid := range s.worker.restoreKnown {
		delete(s.worker.restoreKnown, sid)
		i := sort.Search(len(a.Sessions), func(i int) bool { return a.Sessions[i].SessionID >= sid })
		if i == len(a.Sessions) || a.Sessions[i].SessionID != sid {
			continue
		}
		span := &a.Sessions[i]
		span.EnterStart = int32(len(a.Entered))
		var known map[int64]struct{}
		a.Entered, known = s.appendArrivalLocked(a.Entered, sid)
		span.EnterEnd = int32(len(a.Entered))
		span.StayedDirect = nil
		span.StayEnd = span.StayStart
		// Old surroundings can be entirely unknown on the destination.
		for _, id := range a.Exited[span.ExitStart:span.ExitEnd] {
			known[id] = struct{}{}
		}
		rev := s.foiOrphanKnown[sid]
		var extra []int64
		for id := range rev {
			if _, listed := known[id]; !listed {
				extra = append(extra, id)
			}
		}
		slices.Sort(extra)
		a.AppendSessionExited(sid, extra)
		revisions[sid] = rev
		delete(s.foiOrphanKnown, sid)
		delete(s.exitAvatarView, sid)
	}
	return revisions
}
