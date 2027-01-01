package golem

import (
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
	ticket     *migration
	canceled   atomic.Bool // source deleted a member and owns completion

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
// Successful teleports reset interpolation on each rate-enabled member.
// Remote moves suspend after replication. The destination installs the
// group at the beginning of a tick. Rejections resume on the source.
// Cross-Worker teleports return ErrWorkerBusy during a navigation traversal
// by any member. Finish or stop the traversal before retrying.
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
	if stopped || w.gateway.root.messagesStopped.Load() {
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
		h.complete(w.teleportLocal(h))
		return nil
	}
	if h.traversing() {
		return ErrWorkerBusy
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

type refusedCrossing struct {
	point        Point
	destination  WorkerID
	revision     uint64
	tick         uint64
	waitProgress bool
}

func (w *Worker) rememberRefusal(m *migration) {
	h, dst := m.entity, m.destination
	if h.target != nil {
		return
	}
	e, ok := w.Get(h.id)
	if !ok {
		return
	}
	// A deferred deletion or return hook can already have reused this ID.
	for _, k := range h.component.members {
		if k.id == h.id && k.lifetime != w.gateway.authority(h.id).lifetime {
			return
		}
	}
	r := refusedCrossing{point: entityPoint(e), destination: dst.id, revision: m.policy, tick: w.tick}
	if m.recalled {
		if !errors.Is(m.failure, ErrWorkerUnavailable) {
			return
		}
		r.waitProgress = true
		r.tick = m.recallTick
	}
	if w.blocked == nil {
		w.blocked = make(map[int64]refusedCrossing)
	}
	w.blocked[h.id] = r
}

func (w *Worker) offerCrossing(id int64, to WorkerID) {
	dst := w.gateway.workers[to]
	if q, ok := w.blocked[id]; ok {
		if q.destination == to {
			if q.waitProgress {
				if dst.progress.tick.Load() == q.tick {
					return
				}
			} else if q.revision == dst.admissionRevision.Load() {
				delay := uint64(w.config.TickRate)
				if e, live := w.Get(id); live && q.point != entityPoint(e) {
					delay = (delay + 3) / 4
				}
				if w.tick-q.tick < delay {
					return
				}
			}
		}
		delete(w.blocked, id)
	}
	if dst.migrationStalled() {
		return
	}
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
	if !h.traversing() {
		_ = h.offer(to)
	}
}

func (h *handoff) reject(to WorkerID, err error) {
	w := h.source
	reason := fmt.Sprintf("entity %d to Worker %d: %v", h.id, to, err)
	if last := w.counters.reason.Load(); last == nil || *last != reason {
		w.counters.reason.Store(&reason)
	}
	w.counters.rejected.Add(1)
	w.handoffStats.Rejected++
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
	dst := src.gateway.workers[to]
	if len(src.departures) >= maxTransfers {
		dst.arrivals.refuse()
		return ErrWorkerBusy
	}
	if !dst.arrivals.reserve() {
		return ErrWorkerBusy
	}
	kind := crossingMove
	if h.target != nil {
		kind = teleportMove
	}
	m := src.newMigration(dst, kind)
	m.entity = h
	h.ticket = m
	m.started = h.start
	src.departures = append(src.departures, m)
	for _, k := range h.component.members {
		src.outgoing[k.id] = h
	}
	return nil
}

func (h *handoff) release() {
	for _, m := range h.component.members {
		if h.source.outgoing[m.id] == h {
			delete(h.source.outgoing, m.id)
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
// Replacing it allows an immediate automatic retry. Otherwise a refusal
// delays retries by 250 ms while moving or one second at rest, rounded
// up to whole simulation ticks on the source.
func (w *Worker) AdmitTransfer(fn func(int64, Point) error) {
	w.admission = fn
	w.admissionRevision.Add(1)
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

// Traversal actions may retain game objects. They must finish on their owner.
func (h *handoff) traversing() bool {
	if n := h.source.navigation; n != nil {
		for _, k := range h.component.members {
			if a := n.agents[k.id]; a != nil && a.traversal != nil {
				return true
			}
		}
	}
	return false
}
