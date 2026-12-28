package golem

import (
	"cmp"
	"errors"
	"fmt"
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

type request struct {
	id       int64
	lifetime uint64
	apply    func(*Worker, Entity)
}

// SendRequest queues immutable game data for the target's authoritative tick.
// The handler must validate gameplay rules and must not capture mutable source
// state. Delivery follows the entity across transfers and expires on deletion.
func SendRequest[T any](from *Worker, id int64, value T, handle func(*Worker, Entity, T)) error {
	if from.partition == nil || handle == nil {
		return ErrPartitioned
	}
	a := from.gateway.authority(id)
	if a.worker == nil {
		return ErrAuthority
	}
	r := &request{id: id, lifetime: a.lifetime, apply: func(w *Worker, e Entity) { handle(w, e, value) }}
	select {
	case a.worker.requests <- r:
		return nil
	default:
		return ErrWorkerBusy
	}
}

func (w *Worker) drainRequests() {
	pending := w.retryRequests
	w.retryRequests = nil
	for n := min(len(w.requests), cap(w.requests)-len(pending)); n > 0; n-- {
		pending = append(pending, <-w.requests)
	}
	for _, r := range pending {
		a := w.gateway.authority(r.id)
		if a.worker == nil || a.lifetime != r.lifetime {
			continue
		}
		if a.worker != w {
			select {
			case a.worker.requests <- r:
			default:
				w.retryRequests = append(w.retryRequests, r)
			}
		} else if e, ok := w.Get(r.id); ok {
			r.apply(w, e)
		}
	}
}

// TeleportTarget uses XY for 2D and XYZ for 3D. A zero rotation preserves
// the current anchor rotation. Placement defaults to zero penetration.
type TeleportTarget struct {
	Position  p.Vec3
	Rotation  p.Quat
	Placement PhysicsPlacementPolicy
}

type handoff struct {
	id     int64
	source *Worker
	gen    uint64
	target *TeleportTarget
	result chan error
	start  time.Time
}

func (h *handoff) complete(err error) {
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

// Teleport requests a direct transfer on the authoritative Worker tick.
// Read the single completion asynchronously. Never wait from a tick callback.
func (w *Worker) Teleport(id int64, t TeleportTarget) <-chan error {
	result := make(chan error, 1)
	complete := func(err error) <-chan error {
		result <- err
		close(result)
		return result
	}
	w.lifeMu.Lock()
	stopped := w.life == lifecycleStopped || w.life == lifecycleStopping
	w.lifeMu.Unlock()
	if stopped {
		return complete(ErrServerNotRunning)
	}
	e, ok := w.Get(id)
	if !ok {
		return complete(ErrAuthority)
	}
	if !t.Position.Valid() || !p.Finite(t.Placement.MaxPenetration) || t.Placement.MaxPenetration < 0 || t.Rotation != (p.Quat{}) && !t.Rotation.Valid() {
		return complete(p.ErrInvalid)
	}
	q := targetPoint(e, t)
	dest, valid := w.partition.Locate(q)
	if !valid {
		return complete(p.ErrInvalid)
	}
	if _, ok := e.(registry.Spatial3DEntity); ok {
		if _, ok := e.(registry.Position3DWriter); !ok {
			return complete(p.ErrUnsupported)
		}
	} else if _, ok := e.(PositionWriter); !ok {
		return complete(p.ErrUnsupported)
	}
	if w.outgoing[id] != nil {
		return complete(ErrWorkerBusy)
	}
	if dest == w.id {
		if err := w.checkLanding(w, id, t); err != nil {
			return complete(err)
		}
		if w.admission != nil {
			if err := w.admission(id, q); err != nil {
				return complete(err)
			}
		}

		if ps := w.physics; ps != nil && ps.agents[id] != nil {
			state, err := w.PhysicsBody(id)
			if err != nil {
				return complete(err)
			}
			pose := state.Anchor
			pose.Position = t.Position
			if t.Rotation != (p.Quat{}) {
				pose.Rotation = t.Rotation
			}
			if err := w.TeleportPhysicsWithPolicy(id, pose, t.Placement); err != nil {
				return complete(err)
			}
		} else {
			if b, ok := w.space0.collision.(mobile2D); ok {
				b.TeleportBody(id, q.X, q.Y)
			}
			setTarget(e, t)
		}
		if path := w.paths[id]; path != nil {
			path.ResetPath()
		}
		if n := w.navigation; n != nil && n.agents[id] != nil {
			w.StopNavigation(id)
			w.ReprojectNavigation(id)
		}
		return complete(nil)
	}
	w.offerMove(id, dest, &t, result)
	return result
}

func setTarget(e Entity, t TeleportTarget) {
	if v, ok := e.(registry.Position3DWriter); ok {
		v.SetPosition3D(t.Position.X, t.Position.Y, t.Position.Z)
	} else {
		e.(PositionWriter).SetPosition(t.Position.X, t.Position.Y)
	}
}

func (w *Worker) offerMove(id int64, to WorkerID, t *TeleportTarget, result chan error) {
	h := &handoff{id: id, source: w, gen: w.AuthorityGeneration(id), target: t, result: result, start: time.Now()}
	// The source is still running. No live pointer is read through the offer.
	select {
	case w.gateway.workers[to].transfers <- h:
		w.outgoing[id] = h
	default:
		h.complete(ErrWorkerBusy)
		w.counters.rejected.Add(1)
	}
}

func (w *Worker) acceptPending() {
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
	batch := make([]*handoff, 0, len(w.pending))
	for h := range w.pending {
		batch = append(batch, h)
	}
	slices.SortFunc(batch, func(a, b *handoff) int {
		if a.source.id != b.source.id {
			return cmp.Compare(a.source.id, b.source.id)
		}
		return cmp.Compare(a.id, b.id)
	})
	for _, h := range batch {
		src := h.source
		// Only the two participants rendezvous. A busy peer never blocks a
		// simulation goroutine, including when both peers cross simultaneously.
		if !src.gate.TryLock() {
			w.counters.retries.Add(1)
			continue
		}
		delete(w.pending, h)
		w.counters.waiting.Store(int64(len(w.pending)))
		if src.outgoing[h.id] == h {
			err := w.adopt(h)
			delete(src.outgoing, h.id)
			if err != nil {
				src.counters.rejected.Add(1)
			} else {
				src.counters.transfers.Add(1)
				elapsed := int64(time.Since(h.start))
				src.handoffStats.Completed++
				src.handoffStats.Latency += time.Duration(elapsed)
				src.handoffStats.MaxLatency = max(src.handoffStats.MaxLatency, time.Duration(elapsed))
				src.counters.latency.Store(elapsed)
				src.counters.longest.Store(max(elapsed, src.counters.longest.Load()))
			}
			h.complete(err)
		}
		src.gate.Unlock()
	}
}

func (w *Worker) adopt(h *handoff) error {
	src, id := h.source, h.id
	a := w.gateway.authority(id)
	if a.worker != src || a.generation != h.gen {
		return ErrAuthority
	}
	e, ok := src.Get(id)
	if !ok {
		return ErrAuthority
	}
	q := entityPoint(e)
	if h.target != nil {
		q = targetPoint(e, *h.target)
	}
	if dst, ok := w.partition.Locate(q); !ok || dst != w.id {
		return ErrAuthority
	}
	if w.admission != nil {
		if err := w.admission(id, q); err != nil {
			return err
		}
	}
	if _, exists := w.Get(id); exists {
		return fmt.Errorf("golem: destination already owns %d", id)
	}
	if err := src.servicesQuiescent("handoff"); err != nil {
		return err
	}
	if err := w.servicesQuiescent("handoff"); err != nil {
		return err
	}
	if err := w.moveServices(src, e, h.target); err != nil {
		return err
	}

	// No fallible preparation remains. Both tick loops stay excluded through
	// publication, including rebinding the dirty reporter and the session.
	owner, owned := src.reg.Owner(id)
	src.interestMu.Lock()
	group := src.visibility.EntityGroup(id)
	src.visibility.RemoveEntity(id)
	src.interestMu.Unlock()
	src.reg.Withdraw(id, !e.IsGlobal() && !w.partition.sees(src.id, q))
	if b, ok := e.(ServerBinder); ok {
		b.BindServer(w.Server)
	}
	if owned {
		mustAdopt(w.reg.AddOwnedWithoutSpawn(e, owner))
	} else {
		mustAdopt(w.reg.AddWithoutSpawn(e))
	}
	if h.target != nil {
		setTarget(e, *h.target)
		if b, ok := e.(registry.StateRevisionBumper); ok {
			b.BumpStateRevision()
		}
	}
	w.finishServices(e)
	w.SetEntityVisibilityGroup(id, group)
	a.worker = w
	a.landing = q
	a.generation = w.gateway.version.Add(1)
	a.revoked.Store(true)
	a.revoked = new(atomic.Bool)
	w.gateway.owners.Store(id, a)
	pub := src.published[id]
	delete(src.published, id)
	if pub == nil {
		pub = &publication{}
	}
	pub.peers.set(w.id, false)
	pub.generation = a.generation
	pub.last = nil
	pub.retry = true
	w.published[id] = pub
	if e.IsGlobal() || w.partition.sees(src.id, q) {
		snap, err := w.capture(e, a.generation, nil)
		if err == nil {
			err = src.acceptSample(snap, a.revoked)
		}
		if err != nil {
			w.fault = err
		}
		pub.peers.set(src.id, true)
	}
	w.moveSession(src, id)
	if w.arrive != nil {
		w.arrive(e, src.id)
	}
	return nil
}

func mustAdopt(err error) {
	if err != nil {
		panic(err)
	}
}

// AdmitTransfer installs the destination's terrain/streaming coverage check.
// It runs on the destination tick before any mutation.
func (w *Worker) AdmitTransfer(fn func(int64, Point) error) { w.admission = fn }

func (w *Worker) moveSession(src *Worker, id int64) {
	src.avatarMu.Lock()
	sid, ok := src.avatarSession[id]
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
	w.avatarMu.Unlock()
	src.interestMu.Lock()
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
	if revisions == nil && has {
		revisions = make(map[int64]uint64)
	}
	if inTransit {
		known = previous
	} else {
		for eid := range known {
			revisions[eid] = src.reg.ExitRevision(eid)
		}
	}
	src.interestMu.Unlock()
	w.interestMu.Lock()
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
	}
	return revisions
}
