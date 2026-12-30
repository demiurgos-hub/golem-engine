package golem

import (
	"sync"

	"github.com/demiurgos-hub/golem-engine/golem/interest"
)

// Queries read one committed audience under one shard lock, without
// touching a Worker, the authority directory, or the interest grid.
const audienceShards = 64

type audienceIndex [audienceShards]struct {
	sync.RWMutex
	entities map[int64]entityAudience
}

type entityAudience struct {
	lifetime uint64
	// The Worker that last committed this session's visibility. A handoff
	// keeps the entry until the destination commits its refresh or exit.
	sessions map[int64]*Worker
}

func audienceBucket(id int64) uint64 { return uint64(id) % audienceShards }

// A new claim can reuse an ID inside OnRemove. Detach the old audience
// before any binding, setup or spawn callback can observe the replacement.
func (idx *audienceIndex) claim(id int64, lifetime uint64) {
	shard := &idx[audienceBucket(id)]
	shard.Lock()
	if shard.entities == nil {
		shard.entities = make(map[int64]entityAudience)
	}
	old := shard.entities[id]
	shard.entities[id] = entityAudience{lifetime: lifetime}
	shard.Unlock()
	old.invalidate(id)
}

// Only authoritative deletion ends a lifetime. Neither withdrawal of a
// replica nor adoption of a new authority generation retires an audience.
func (idx *audienceIndex) retire(id int64, lifetime uint64) {
	shard := &idx[audienceBucket(id)]
	shard.Lock()
	old := shard.entities[id]
	if old.lifetime != lifetime {
		shard.Unlock()
		return
	}
	delete(shard.entities, id)
	shard.Unlock()
	old.invalidate(id)
}

func (old entityAudience) invalidate(id int64) {
	// The detached map has no other writers. If a replacement arrives
	// before a subscriber's next diff, its old slot must not count as a stay.
	for _, w := range old.sessions {
		w.audience.invalidate(id)
	}
}

func (idx *audienceIndex) sessions(id int64) []int64 {
	shard := &idx[audienceBucket(id)]
	shard.RLock()
	members := shard.entities[id].sessions
	var ids []int64
	if len(members) != 0 {
		ids = make([]int64, 0, len(members))
		for sid := range members {
			ids = append(ids, sid)
		}
	}
	shard.RUnlock()
	return ids
}

func (w *Worker) removeAudience(sid int64, known, previous map[int64]struct{}) {
	if previous != nil {
		known = previous
	}
	for id := range known {
		shard := &w.gateway.audiences[audienceBucket(id)]
		shard.Lock()
		members := shard.entities[id].sessions
		if previous != nil || members[sid] == w {
			delete(members, sid)
		}
		shard.Unlock()
	}
}

// A deleted lifetime can disappear in transit, even if a replacement
// already occupies the destination's grid slot. Retain the exit revision
// separately but never apply the old session's hysteresis to the new ID.
func (w *Worker) filterArrival(sid int64, known map[int64]struct{}) {
	for id := range known {
		shard := &w.gateway.audiences[audienceBucket(id)]
		shard.RLock()
		_, present := shard.entities[id].sessions[sid]
		shard.RUnlock()
		// A missing anchor freezes local slots, even for newly restricted
		// entities. Never include a denied slot in the reliable refresh.
		if !present || !w.visibility.Allows(sid, id) {
			delete(known, id)
		}
	}
}

type audienceChange struct {
	id, sid  int64
	enter    bool
	lifetime uint64 // captured under the shard lock for pending enters
}

type audiencePass struct {
	changes [audienceShards][]audienceChange // Worker-local, reused across ticks
	queued  map[int64]bool                   // sessions awaiting a reliable spawn batch
	mu      sync.Mutex
	retired map[int64]struct{} // written by deleting Workers
}

func (p *audiencePass) invalidate(id int64) {
	p.mu.Lock()
	if p.retired == nil {
		p.retired = make(map[int64]struct{})
	}
	p.retired[id] = struct{}{}
	p.mu.Unlock()
}

// The ordinary diff handles IDs gone from this grid. For same-pass reuse,
// retain prior recipients for an exit but require a new visibility decision.
func (w *Worker) resetReusedIDs() {
	p := w.audience
	p.mu.Lock()
	retired := p.retired
	p.retired = nil
	p.mu.Unlock()
	for id := range retired {
		if _, live := w.interest.LookupSlot(id); !live {
			continue
		}
		a := w.gateway.authority(id)
		if r := w.replicas[id]; r != nil && (a.worker == nil && a.transit == nil || r.sample.Generation < a.lifetime) {
			// Deletion raced this tick after replica ingress.
			p.invalidate(id)
			continue
		}
		for _, sid := range w.interest.ForgetEntity(id) {
			orphans := w.foiOrphanKnown[sid]
			if orphans == nil {
				orphans = make(map[int64]uint64)
				w.foiOrphanKnown[sid] = orphans
			}
			orphans[id] = 0
		}
	}
}

func (w *Worker) stageAudience(sid int64, entered, exited []int64) {
	if len(entered)+len(exited) == 0 || w.localSessions[sid] == nil {
		return
	}
	for _, id := range exited {
		i := audienceBucket(id)
		w.audience.changes[i] = append(w.audience.changes[i], audienceChange{id: id, sid: sid})
	}
	if len(entered) == 0 {
		return
	}
	if w.audience.queued == nil {
		w.audience.queued = make(map[int64]bool)
	}
	w.audience.queued[sid] = false
	for _, id := range entered {
		i := audienceBucket(id)
		w.audience.changes[i] = append(w.audience.changes[i], audienceChange{id: id, sid: sid, enter: true})
	}
}

// Commit exits before any replication callbacks and keep prior members
// eligible through arrival refreshes. New members wait for their spawns.
func (w *Worker) prepareAudiences(diffs map[int64]*interest.Diff) {
	if diffs != nil {
		for sid, d := range diffs {
			w.stageAudience(sid, d.Entered, d.Exited)
		}
	} else {
		a := &w.diffArena
		if len(a.Entered)+len(a.Exited) == 0 {
			return
		}
		for _, d := range a.Sessions {
			w.stageAudience(d.SessionID, a.Entered[d.EnterStart:d.EnterEnd], a.Exited[d.ExitStart:d.ExitEnd])
		}
	}
	p := w.audience
	for i, changes := range p.changes {
		if len(changes) == 0 {
			continue
		}
		shard := &w.gateway.audiences[i]
		pending := changes[:0]
		shard.Lock()
		for _, c := range changes {
			e, ok := shard.entities[c.id]
			if !c.enter {
				delete(e.sessions, c.sid)
				continue
			}
			// An independent authority may have deleted or replaced a
			// replica since the start of this tick. Generation numbers
			// advance across moves, but never span two lifetimes.
			r := w.replicas[c.id]
			if !ok || r != nil && r.sample.Generation < e.lifetime {
				if r != nil {
					w.audience.invalidate(c.id)
				}
				continue
			}
			if e.sessions[c.sid] != nil {
				e.sessions[c.sid] = w
				continue
			}
			c.lifetime = e.lifetime
			pending = append(pending, c)
		}
		shard.Unlock()
		p.changes[i] = pending
	}
}

// Each recipient's enters share one reliable batch, even in datagram mode.
func (s *Server) audienceSpawnsQueued(sid int64) {
	if s.Partitioned() {
		s.worker.audience.queued[sid] = true
	}
}

// Publish accepted batches together per shard, including on an error after
// partial submission. OnUpdates or a concurrent RemoveFOI can revoke a
// decision while we serialize, and another Worker can replace a lifetime.
func (w *Worker) commitAudienceEnters() {
	p := w.audience
	if len(p.queued) == 0 {
		return
	}
	w.interestMu.Lock()
	defer w.interestMu.Unlock()
	for i, changes := range p.changes {
		if len(changes) == 0 {
			continue
		}
		shard := &w.gateway.audiences[i]
		shard.Lock()
		for _, c := range changes {
			e := shard.entities[c.id]
			if c.lifetime != e.lifetime {
				p.invalidate(c.id)
				continue
			}
			if !p.queued[c.sid] || !w.interest.SessionKnows(c.sid, c.id) {
				continue
			}
			if e.sessions == nil {
				e.sessions = make(map[int64]*Worker)
				shard.entities[c.id] = e
			}
			e.sessions[c.sid] = w
		}
		shard.Unlock()
		p.changes[i] = changes[:0]
	}
	clear(p.queued)
}
