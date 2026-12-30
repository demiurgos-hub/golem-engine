package golem

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"

	net "github.com/demiurgos-hub/golem-engine/golem/net"
)

// Gateway owns admission and the session routes for a single listener.
// Connections keep their transport queues for their entire lifetime.
type Gateway struct {
	shutdownOnce     sync.Once
	root             *Server
	listener         *net.Listener
	partition        *Partitioner
	workers          []*Worker
	audiences        *audienceIndex // partitioned servers only
	snapshots        partitionSnapshots
	moving           atomic.Int32
	broadcastTransit sync.Map // suspended session IDs retain their last broadcast assignment
	routes           sync.Map // session ID -> *sessionRoute
	owners           sync.Map // entity ID -> authority, briefly *authorityChange during handoff
	version, token   atomic.Uint64
}

type sessionRoute struct {
	owner       *Worker
	epoch       uint64
	listed      bool
	mu          sync.Mutex
	session     *Session
	queued      []pendingMsg
	spare       []pendingMsg
	feedback    []net.EventualStateDelivery
	resync      map[int64]struct{}
	closed      bool
	move        *sessionMove // only the current Worker touches these continuations
	packetTail  []playerInput
	failureTail []playerFailure
	commands    playerSequence    // owned by the session's Worker
	finished    playerCompletions // protected by mu, posted by destination Workers
	doneSeq     atomic.Uint64     // last completed remote order, including expired inputs

	refreshAck bool // protected by mu, an ordered stream receipt awaiting the tick
}

// Only one notification is outstanding per session assignment. Check the
// epoch too: a migration can reverse before the original owner drains.
type routeNotice struct {
	route *sessionRoute
	epoch uint64
}

func (r *sessionRoute) notifyLocked() {
	w := r.owner
	if w == nil || r.listed {
		return
	}
	r.listed = true
	w.readyMu.Lock()
	w.notices = append(w.notices, routeNotice{r, r.epoch})
	w.readyMu.Unlock()
}

// attach creates the only physical listener and installs the callbacks before
// any endpoint is exposed. Single-Worker games keep the existing ingress queue.
func (g *Gateway) attach(connect func(*Session) WorkerID) {
	s := g.root
	cfg := s.config
	s.listener = net.NewListener(s.reg, net.Config{
		Addr:                            cfg.Addr,
		Path:                            cfg.Path,
		Transport:                       cfg.Transport,
		TLSCertFile:                     cfg.TLSCertFile,
		TLSKeyFile:                      cfg.TLSKeyFile,
		DevSelfSignedCert:               cfg.DevSelfSignedCert,
		TLSReloadInterval:               cfg.TLSReloadInterval,
		WebTransportAllowedOrigins:      cfg.WebTransportAllowedOrigins,
		WebTransportAllowSameHostOrigin: cfg.WebTransportAllowSameHostOrigin,
		WebTransportSocketCount:         cfg.WebTransportSocketCount,
		StaticDir:                       cfg.StaticDir,
		MapDir:                          cfg.MapDir,
	})
	g.listener = s.listener
	s.listener.SetDefaultEntityWrapper(WrapEntityUpdate)
	if s.interest != nil {
		s.listener.SetInterestEnabled(true)
	} else {
		// Broadcast mode: recipient-aware connect snapshots exclude grouped
		// entities from non-members using a point-in-time Allows selection.
		// Known state is seeded only after every entity frame succeeds.
		s.listener.SetEntitySnapshotFunc(s.entitySnapshotForSession)
		s.listener.SetEntitySnapshotCompleteFunc(s.commitBroadcastSnapshotKnown)
	}
	s.listener.SetWorldSnapshotFunc(s.worldSnapshotFrames)
	// Wire listener session-event hooks to enqueue methods so that user
	// callbacks always fire on the tick goroutine rather than the connection
	// goroutine. OnConnect/OnMessage/OnDisconnect on Server only store the
	// user callback; they never touch the listener.
	s.listener.SetSessionAdmission(s.admitSession)
	if g.partition != nil {
		g.install(connect)
		return
	}
	s.listener.OnConnect(s.enqueueConnect)
	s.listener.OnMessage(s.enqueueMessage)
	s.listener.OnDatagram(s.enqueueDatagram)
	s.listener.OnReliableUnordered(s.enqueueReliableUnordered)
	s.listener.OnReliableOrdered(s.enqueueReliableOrdered)
	s.listener.OnBorrowedEventualStateFeedback(s.enqueueEventualStateFeedback)
	s.listener.OnSpaceAck(s.enqueueSpaceAck)
	s.listener.OnEntityResync(s.enqueueEntityResync)
	s.listener.OnDisconnect(s.enqueueDisconnect)
	s.listener.OnUpgradeAbandoned(s.enqueueUpgradeAbandoned)

}

// install routes ingress to per-session queues. Only the tick owner drains
// them, so an input racing a handoff never needs forwarding or replay.
func (g *Gateway) install(choose func(*Session) WorkerID) {
	l := g.listener
	var rr atomic.Uint64
	l.OnConnect(func(s *Session) {
		id := WorkerID((rr.Add(1) - 1) % uint64(len(g.workers)))
		if choose != nil {
			id = choose(s)
		}
		if id < 0 || int(id) >= len(g.workers) {
			g.workers[0].enqueueUpgradeAbandoned(s.Data)
			s.RequestCloseWithReason("invalid initial Worker")
			return
		}
		// The listener has already delivered the world snapshot. Include
		// this assignment in subsequent pushes even before the next drain.
		w := g.workers[id]
		w.sessionMu.Lock()
		if w.admitting == nil {
			w.admitting = make(map[int64]struct{})
		}
		w.admitting[s.ID] = struct{}{}
		w.sessionMu.Unlock()
		g.routes.Store(s.ID, &sessionRoute{session: s})
		w.enqueueConnect(s)
	})
	add := func(kind msgKind) func(*Session, []byte) {
		return func(s *Session, b []byte) {
			if r := g.route(s.ID); r != nil {
				r.mu.Lock()
				if !r.closed {
					if len(r.queued) >= 256 {
						r.mu.Unlock()
						s.RequestCloseWithReason("input backlog")
						return
					}
					r.queued = append(r.queued, pendingMsg{kind: kind, sess: s, data: slices.Clone(b)})
					r.notifyLocked()
				}
				r.mu.Unlock()
			}
		}
	}
	l.OnMessage(add(msgMessage))
	l.OnDatagram(add(msgDatagram))
	l.OnReliableOrdered(add(msgReliableOrdered))
	l.OnReliableUnordered(add(msgReliableUnordered))
	l.OnDisconnect(func(s *Session) {
		if r := g.route(s.ID); r != nil {
			r.mu.Lock()
			r.closed = true
			r.notifyLocked()
			r.mu.Unlock()
		}
	})
	l.OnBorrowedEventualStateFeedback(func(s *Session, b []net.EventualStateDelivery) {
		if r := g.route(s.ID); r != nil {
			r.mu.Lock()
			r.feedback = append(r.feedback, b...)
			r.notifyLocked()
			r.mu.Unlock()
		}
	})
	l.OnEntityResync(func(s *Session, id int64) {
		if r := g.route(s.ID); r != nil && id > 0 {
			r.mu.Lock()
			if r.resync == nil {
				r.resync = make(map[int64]struct{})
			}
			if len(r.resync) < 4096 {
				r.resync[id] = struct{}{}
				r.notifyLocked()
			}
			r.mu.Unlock()
		}
	})
	// Partitioned Workers stay in space zero. A same-space receipt follows
	// the route and its tracker across any number of handoffs.
	l.OnSpaceAck(func(s *Session, transition uint64) {
		if r := g.route(s.ID); r != nil && transition == 0 {
			r.mu.Lock()
			r.refreshAck = true
			r.notifyLocked()
			r.mu.Unlock()
		}
	})
	l.OnUpgradeAbandoned(g.workers[0].enqueueUpgradeAbandoned)
}

func (g *Gateway) route(id int64) *sessionRoute {
	r, _ := g.routes.Load(id)
	if r == nil {
		return nil
	}
	return r.(*sessionRoute)
}

func (g *Gateway) shutdown() {
	g.shutdownOnce.Do(g.close)
}

func (g *Gateway) close() {
	for _, w := range g.workers {
		w.settleEntities(true)
		w.settleSessions(true)
	}
	g.listener.CloseSessions()
	for _, w := range g.workers {
		w.upgradeHooked = g.root.upgradeHooked
		w.onUpgradeAbandoned = g.root.onUpgradeAbandoned
		w.finishSessionEvents()
		w.sessionMu.Lock()
		w.admitting = nil
		w.sessionMu.Unlock()
		for _, r := range w.localSessions {
			r.move = nil
			r.packetTail = nil
			r.failureTail = nil
			r.commands = playerSequence{}
			r.finished = playerCompletions{}
		}
		for _, h := range w.outgoing {
			if h.tickResult == nil {
				h.complete(ErrServerNotRunning)
			}
		}
		clear(w.outgoing)
		clear(w.pending)
		for len(w.transfers) > 0 {
			<-w.transfers
		}
		w.counters.waiting.Store(0)
		w.teleports = nil
		w.teleportCount = 0
	}
	g.broadcastTransit.Clear()
	g.routes.Clear()
}

func (w *Worker) drainRoutes() {
	// Never hold readyMu while locking a session or running game code.
	w.readyMu.Lock()
	ready := w.notices
	w.notices = w.drained[:0]
	w.readyMu.Unlock()
	for _, notice := range ready {
		r := notice.route
		r.mu.Lock()
		if r.owner != w || r.epoch != notice.epoch {
			r.mu.Unlock()
			continue
		}
		if r.move != nil {
			r.listed = false
			r.mu.Unlock()
			continue
		}
		id := r.session.ID
		batch, feedback, resync, closed := r.queued, r.feedback, r.resync, r.closed
		refreshAck := r.refreshAck
		r.refreshAck = false
		finished := r.finished
		r.finished = playerCompletions{}
		r.queued = r.spare
		r.feedback = nil
		r.resync = nil
		r.listed = false
		r.mu.Unlock()
		if finished.count != 0 || len(r.failureTail) != 0 || len(r.commands.pending) != 0 {
			w.resumePlayerCommands(r, finished)
		}
		for r.move == nil && len(r.packetTail) > 0 {
			cmd := r.packetTail[0]
			r.packetTail[0] = playerInput{}
			r.packetTail = r.packetTail[1:]
			if err := w.RoutePlayerCommand(id, cmd.key.id, cmd.value, cmd.lane); err != nil {
				w.reportPlayerError(r.session, cmd.lane, err)
			}
		}
		for i, m := range batch {
			if r.move != nil {
				// The rest of this already admitted batch precedes later ingress.
				r.mu.Lock()
				r.queued = append(slices.Clone(batch[i:]), r.queued...)
				r.mu.Unlock()
				break
			}
			w.dispatchSessionEvent(m)
		}
		clear(batch)
		r.spare = batch[:0]
		if closed && r.move == nil {
			// A completion will wake the current owner, even after a handoff.
			if r.commands.inFlight != 0 {
				continue
			}
			w.unroute(id)
			w.gateway.routes.Delete(id)
			w.dispatchSessionEvent(pendingMsg{kind: msgDisconnect, sess: r.session})
			continue
		}
		w.enqueueEventualStateFeedback(r.session, feedback)
		if refreshAck {
			if t := w.eventualTrackers[id]; t != nil {
				t.acknowledgeRefresh(0)
			}
		}
		for eid := range resync {
			w.storeEntityResync(id, eid)
		}
	}
	clear(ready)
	w.drained = ready[:0]
}

func compareRoute(entry net.SessionEntry, id int64) int { return cmp.Compare(entry.ID, id) }

func (w *Worker) routeSession(r *sessionRoute) {
	w.sessionMu.Lock()
	defer w.sessionMu.Unlock()
	id := r.session.ID
	delete(w.admitting, id)
	w.gateway.broadcastTransit.Delete(id)
	i, found := slices.BinarySearchFunc(w.ordered, id, compareRoute)
	entry := net.SessionEntry{ID: id, Session: r.session, Transport: r.session.TransportKind()}
	if !found {
		w.ordered = slices.Insert(w.ordered, i, entry)
	} else {
		w.ordered[i] = entry
	}
	w.localSessions[id] = r
	r.mu.Lock()
	r.owner, r.listed = w, false
	r.epoch++
	if len(r.queued) != 0 || len(r.feedback) != 0 || len(r.resync) != 0 || r.refreshAck || r.closed || r.finished.count != 0 {
		r.notifyLocked()
	}
	r.mu.Unlock()
}

func (w *Worker) unroute(id int64) {
	w.sessionMu.Lock()
	defer w.sessionMu.Unlock()
	if i, found := slices.BinarySearchFunc(w.ordered, id, compareRoute); found {
		w.ordered = slices.Delete(w.ordered, i, i+1)
	}
	if r := w.localSessions[id]; r != nil {
		r.mu.Lock()
		r.owner = nil
		r.mu.Unlock()
		delete(w.localSessions, id)
	}
}

func (s *Server) sessionIDs() []int64 {
	if !s.Partitioned() || s.worker == nil {
		return s.listener.SessionIDs()
	}
	return s.worker.assignedSessionIDs(false)
}

// World updates also cover sessions between the snapshot and OnConnect.
// Take both sets under the same lock as routeSession to avoid gaps or repeats.
func (w *Worker) assignedSessionIDs(includeAdmissions bool) []int64 {
	w.sessionMu.RLock()
	defer w.sessionMu.RUnlock()
	var pending map[int64]struct{}
	if includeAdmissions {
		pending = w.admitting
	}
	ids := make([]int64, len(w.ordered), len(w.ordered)+len(pending))
	for i, r := range w.ordered {
		ids[i] = r.ID
	}
	for id := range pending {
		ids = append(ids, id)
	}
	w.gateway.broadcastTransit.Range(func(k, v any) bool {
		if v.(WorkerID) == w.id {
			id := k.(int64)
			if _, ok := w.localSessions[id]; !ok {
				ids = append(ids, id)
			}
		}
		return true
	})
	return ids
}

func (s *Server) appendSessions(dst []net.SessionEntry) []net.SessionEntry {
	if !s.Partitioned() {
		return s.listener.AppendSessionEntries(dst)
	}
	return append(dst, s.worker.ordered...)
}
