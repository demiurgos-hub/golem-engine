package golem

import (
	"slices"
	"sync"
	"sync/atomic"

	net "github.com/demiurgos-hub/golem-engine/golem/net"
)

const authChangeRingSize = 256

type authChangeEvent struct {
	ver uint64
	id  int64
}

// Gateway owns admission and the session routes for a single listener.
// Connections keep their transport queues for their entire lifetime.
type Gateway struct {
	shutdownOnce   sync.Once
	root           *Server
	listener       *net.Listener
	partition      *Partitioner
	workers        []*Worker
	routes         sync.Map // session ID -> *sessionRoute
	owners         sync.Map // entity ID -> *authoritySlot
	version, token atomic.Uint64
	authChangeMu   sync.Mutex
	authChangeVer  atomic.Uint64
	authChanges    [authChangeRingSize]authChangeEvent
}

func (g *Gateway) recordAuthChange(id int64) {
	g.authChangeMu.Lock()
	v := g.authChangeVer.Load() + 1
	g.authChanges[v&(authChangeRingSize-1)] = authChangeEvent{ver: v, id: id}
	g.authChangeVer.Store(v)
	g.authChangeMu.Unlock()
}

// readAuthChanges appends entity IDs whose authority changed (transferred or
// deleted) strictly after since. Returns covered=false if more than
// authChangeRingSize changes occurred.
func (g *Gateway) readAuthChanges(since uint64, dst []int64) ([]int64, uint64, bool) {
	cur := g.authChangeVer.Load()
	if cur == since {
		return dst, cur, true
	}
	g.authChangeMu.Lock()
	cur = g.authChangeVer.Load()
	if cur == since {
		g.authChangeMu.Unlock()
		return dst, cur, true
	}
	if cur-since > authChangeRingSize {
		g.authChangeMu.Unlock()
		return dst, cur, false
	}
	for v := since + 1; v <= cur; v++ {
		ev := g.authChanges[v&(authChangeRingSize-1)]
		if ev.ver != v {
			g.authChangeMu.Unlock()
			return dst, cur, false
		}
		dst = append(dst, ev.id)
	}
	g.authChangeMu.Unlock()
	return dst, cur, true
}

type sessionRoute struct {
	quiet    atomic.Bool // true once drained empty; cleared under mu on enqueue/close
	mu       sync.Mutex
	session  *Session
	queued   []pendingMsg
	feedback []net.EventualStateDelivery
	resync   map[int64]struct{}
	closed   bool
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
		g.routes.Store(s.ID, &sessionRoute{session: s})
		g.workers[id].enqueueConnect(s)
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
					r.quiet.Store(false)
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
			r.quiet.Store(false)
			r.mu.Unlock()
		}
	})
	l.OnBorrowedEventualStateFeedback(func(s *Session, b []net.EventualStateDelivery) {
		if r := g.route(s.ID); r != nil {
			r.mu.Lock()
			r.feedback = append(r.feedback, b...)
			r.quiet.Store(false)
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
				r.quiet.Store(false)
			}
			r.mu.Unlock()
		}
	})
	// Partitioned games have no space transitions.
	l.OnSpaceAck(func(*Session, uint64) {})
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
	g.listener.CloseSessions()
	for _, w := range g.workers {
		w.upgradeHooked = g.root.upgradeHooked
		w.onUpgradeAbandoned = g.root.onUpgradeAbandoned
		w.finishSessionEvents()
		for _, h := range w.outgoing {
			h.complete(ErrServerNotRunning)
		}
	}
	g.routes.Clear()
}

func (w *Worker) drainRoutes() {
	routes := append(w.routeScratch[:0], w.orderedRoutes...)
	defer func() {
		clear(routes)
		w.routeScratch = routes[:0]
	}()
	for _, r := range routes {
		if r.quiet.Load() {
			continue
		}
		r.mu.Lock()
		batch, feedback, resync, closed := r.queued, r.feedback, r.resync, r.closed
		if len(batch) > 0 {
			r.queued = w.routeSpare[:0]
			w.routeSpare = nil
		}
		r.feedback = nil
		r.resync = nil
		r.quiet.Store(true)
		r.mu.Unlock()
		for _, m := range batch {
			w.dispatchSessionEvent(m)
		}
		if len(batch) > 0 {
			clear(batch)
			if cap(batch) <= 64 {
				w.routeSpare = batch[:0]
			}
		}
		id := r.session.ID
		if closed {
			w.unroute(id)
			w.gateway.routes.Delete(id)
			w.dispatchSessionEvent(pendingMsg{kind: msgDisconnect, sess: r.session})
			continue
		}
		if len(feedback) > 0 {
			w.enqueueEventualStateFeedback(r.session, feedback)
		}
		for eid := range resync {
			w.storeEntityResync(id, eid)
		}
	}
}

func (w *Worker) routeSession(r *sessionRoute) {
	w.sessionMu.Lock()
	defer w.sessionMu.Unlock()
	id := r.session.ID
	entry := net.SessionEntry{ID: id, Session: r.session, Transport: r.session.TransportKind()}
	i, found := slices.BinarySearch(w.ordered, id)
	if !found {
		w.ordered = slices.Insert(w.ordered, i, id)
		w.orderedRoutes = slices.Insert(w.orderedRoutes, i, r)
		w.orderedEntries = slices.Insert(w.orderedEntries, i, entry)
	} else {
		w.orderedRoutes[i] = r
		w.orderedEntries[i] = entry
	}
	w.localSessions[id] = r
}

func (w *Worker) unroute(id int64) {
	w.sessionMu.Lock()
	defer w.sessionMu.Unlock()
	if i, found := slices.BinarySearch(w.ordered, id); found {
		w.ordered = slices.Delete(w.ordered, i, i+1)
		w.orderedRoutes = slices.Delete(w.orderedRoutes, i, i+1)
		w.orderedEntries = slices.Delete(w.orderedEntries, i, i+1)
	}
	delete(w.localSessions, id)
}

func (s *Server) sessionIDs() []int64 {
	if !s.Partitioned() || s.worker == nil {
		return s.listener.SessionIDs()
	}
	s.worker.sessionMu.RLock()
	defer s.worker.sessionMu.RUnlock()
	return slices.Clone(s.worker.ordered)
}

func (s *Server) appendSessions(dst []net.SessionEntry) []net.SessionEntry {
	if !s.Partitioned() {
		return s.listener.AppendSessionEntries(dst)
	}
	return append(dst, s.worker.orderedEntries...)
}
