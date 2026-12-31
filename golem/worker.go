package golem

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	"github.com/demiurgos-hub/golem-engine/golem/interest"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// ErrPartitioned reports an operation requiring a single simulation context.
var ErrPartitioned = errors.New("golem: operation requires a single Worker")

// workerSimulation is embedded by value in the local Server view. This
// keeps existing method receivers and the zero-value space intact.
type workerSimulation struct {
	space0               spaceRuntime              // space 0's services; always present
	spaces               map[SpaceID]*spaceRuntime // non-zero spaces with services (tick-owned)
	spaceOrder           []*spaceRuntime           // spaces' runtimes in ascending ID order
	spacedScratch        []registry.SpacedEntity   // per-phase collision entity snapshot
	contactScratch       []collision.Contact       // merged 2D contacts of several spaces
	contactScratch3D     []collision3d.Contact     // merged 3D contacts of several spaces
	navigation           *navigationService        // alias of space0.navigation
	physics              *physicsService           // alias of space0.physics
	contactEventsEnabled bool
	triggerPairs         contactPairs
	solidPairs           contactPairs
	tick                 uint64
	replicationTick      atomic.Uint64     // local cadence, independent of optional wire timestamps
	tickStats            tickStatsRecorder // off-thread TickStats record (written by the tick goroutine)
	onTickStart          []func(tick uint64)
	onTickEnd            []func(tick uint64, wall time.Duration)
	onTick               TickFunc
	onUpdates            UpdateFunc
	replicationObservers replicationObservers
	observerRemoved      []RemovedEntity
	onContact            ContactFunc
	onContact3D          Contact3DFunc
	removalSerializer    RemovalSerializer
	removalAppender      func([]byte, int64, uint64) []byte
	onConnect            func(*Session)
	onMessage            func(*Session, []byte)
	onDatagram           func(*Session, []byte)
	onReliableUnordered  func(*Session, []byte)
	onReliableOrdered    func(*Session, []byte)
	onDisconnect         func(*Session)
}

// Worker owns one tick loop. Its Server is a compatibility view scoped to
// this Worker. Use the parent Server for Run, endpoint and lifecycle operations.
type Worker struct {
	*Server
	transitBroadcast  sync.Map // assigned sessions detached from active input and replication
	progress          workerProgress
	movementEpoch     time.Time     // shared origin, immutable while running
	movementStep      atomic.Uint64 // scheduled tick for this whole simulation step
	arrivals          migrationQueue
	relocations       []*migration
	departures        []*migration
	parked            map[uint64]*parkedServices
	parkedMember      map[int64]*parkedServices
	incident          int // snapshots.boundary
	blocked           map[int64]refusedCrossing
	admissionRevision atomic.Uint64
	returned          func(Entity, WorkerID, error)

	snapshotPrepare  func(SnapshotInfo) (bool, error)
	snapshotCapture  func(*SnapshotCapture) error
	scratch          []Entity
	replicaBuf       []byte
	id               WorkerID
	partition        *Partitioner
	reach            interest.Reach
	footprint        footprintState
	sessionMu        sync.RWMutex // admission and tick-owned session membership
	admitting        map[int64]struct{}
	audience         *audiencePass
	localSessions    map[int64]*sessionRoute
	ordered          []golemnet.SessionEntry
	inbox            replicaTransport
	outboxes         []replicaOutbox
	replicas         map[int64]*replica
	published        map[int64]*publication
	teleports        []*handoff
	teleportCount    int
	outgoing         map[int64]*handoff
	notifying        *workerTransfer
	groups           map[int64]*authorityGroup
	paths            map[int64]*NavAgent
	contactIndex     map[contactIdentity][]contactPair
	restoreKnown     map[int64]map[int64]struct{}
	admission        func(int64, Point) error
	fault            error
	messages         atomic.Pointer[workerMessaging]
	players          playerCommandRouter
	arrive, depart   func(Entity, WorkerID)
	counters         workerCounters
	nextRejectLog    time.Time                                      // owned by the source tick
	observeMigration func(*migration, time.Duration, time.Duration) // optional benchmark observer on destination
	handoffStats     HandoffStats                                   // tick-owned except completion totals under arrivals.mu
	replicaStats     ReplicaStats
	streamWakes      golemnet.StreamWakes
	streamPass       workerStreamPass
	diffPass         workerDiffPass
	eventWakes       golemnet.StreamWakes // sessionMu
	collectEvents    bool

	readyMu sync.Mutex
	notices []routeNotice // readyMu, producers and the tick exchange batches
	drained []routeNotice // spare storage owned by the tick
}

// WorkerStats reports cumulative inter-Worker traffic and authority changes.
// Completed entity transfers are counted on the source at landing. Refused
// counts capacity failures. A recall does not increment Rejected.
// LastRejection describes the latest rejected handoff attempt, or is empty
// before any rejection. It includes the entity ID and destination Worker.
type WorkerStats struct {
	// Incoming reservations include queued and suspended groups and sessions.
	Queued, InTransit, PeakPending                                           int
	Refused, Recalled, Canceled, SessionMoves                                uint64
	QueueTime, TransitTime, Installation, Restoration, Settlement, Callbacks time.Duration
	MaxHandoff                                                               time.Duration
	Transfers, Rejected, Updates, Coalesced, Retries                         uint64
	Pending                                                                  int
	LastHandoff                                                              time.Duration
	LastRejection                                                            string
}
type workerCounters struct {
	recalled, canceled, moved                           atomic.Uint64
	queue, transit, install, restore, settle, callbacks atomic.Int64

	transfers, rejected, updates, coalesced, retries atomic.Uint64
	latency, longest                                 atomic.Int64
	reason                                           atomic.Pointer[string]
}

// Stats samples this Worker's counters without reading live game state.
func (w *Worker) Stats() WorkerStats {
	c := &w.counters
	var reason string
	if last := c.reason.Load(); last != nil {
		reason = *last
	}
	q := &w.arrivals
	queued, transit := q.depth()
	return WorkerStats{
		Queued: queued, InTransit: transit, PeakPending: int(q.peak.Load()), Refused: q.refused.Load(),
		Recalled: c.recalled.Load(), Canceled: c.canceled.Load(), SessionMoves: c.moved.Load(),
		QueueTime: time.Duration(c.queue.Load()), TransitTime: time.Duration(c.transit.Load()), Installation: time.Duration(c.install.Load()), Restoration: time.Duration(c.restore.Load()), Settlement: time.Duration(c.settle.Load()), Callbacks: time.Duration(c.callbacks.Load()),
		LastRejection: reason,
		Transfers:     c.transfers.Load(), Rejected: c.rejected.Load(),
		Updates: c.updates.Load(), Coalesced: c.coalesced.Load(), Retries: c.retries.Load(),
		Pending:     queued + transit,
		LastHandoff: time.Duration(c.latency.Load()), MaxHandoff: time.Duration(c.longest.Load()),
	}
}

// ID returns the Worker's stable site index.
func (w *Worker) ID() WorkerID { return w.id }

// Workers returns a copy in site order. NewServer has one Worker.
func (s *Server) Workers() []*Worker { return slices.Clone(s.gateway.workers) }

// Worker returns the local simulation context, or nil on a partitioned parent.
func (s *Server) Worker() *Worker { return s.worker }

// Partitioned reports whether the Server or its local view uses geographical partitioning.
func (s *Server) Partitioned() bool {
	return s != nil && s.gateway != nil && s.gateway.partition != nil
}

// AuthoritativeCount counts each entity lifetime once, including suspended
// groups. On a partitioned parent it samples the shared authority directory.
func (s *Server) AuthoritativeCount() int {
	if !s.Partitioned() {
		return s.Len()
	}
	n := 0
	s.gateway.owners.Range(func(key, _ any) bool {
		a := s.gateway.authority(key.(int64))
		if a.lifetime != 0 && (s.worker == nil || a.worker == s.worker || a.transit != nil && a.transit.lane.source == s.worker.id) {
			n++
		}
		return true
	})
	return n
}

// Partitioner returns the immutable authority layout.
func (s *Server) Partitioner() *Partitioner { return s.gateway.partition }

// OnTick registers the Worker's tick-owned gameplay callback.
func (w *Worker) OnTick(fn func(float64, *Worker)) {
	if fn == nil {
		w.Server.OnTick(nil)
		return
	}
	w.Server.OnTick(func(dt float64, _ *Server) { fn(dt, w) })
}

// OnTransferSuspend runs on the source immediately before suspension. Treat
// the group as read-only. Pair local cleanup with OnTransferReturn.
func (w *Worker) OnTransferSuspend(fn func(Entity, WorkerID)) { w.depart = fn }

// OnTransferReturn runs on the source once the original group has resumed
// following a rejected or recalled migration, including a failed park after
// suspension notification. Normal gameplay APIs are available again. Member
// deletions take effect after the last return notification.
func (w *Worker) OnTransferReturn(fn func(Entity, WorkerID, error)) { w.returned = fn }

// OnArrival registers setup of local indexes after a committed handoff.
// All members, authority records and avatar routes are installed first.
// A member deleted by a hook remains available through the last arrival.
func (w *Worker) OnArrival(fn func(Entity, WorkerID)) { w.arrive = fn }

// NewPartitionedServer prepares independent simulation loops sharing one endpoint.
// Configure gameplay on Workers before Run. All Workers use space zero.
func NewPartitionedServer(cfg ServerConfig, c PartitionConfig) (*Server, error) {
	p, err := newPartitioner(c)
	if err != nil {
		return nil, err
	}
	if cfg.TickRate > int(time.Second) {
		return nil, errors.New("golem: tick interval below one nanosecond")
	}
	if !(cfg.CellSize > 0) || math.IsInf(cfg.CellSize, 0) {
		return nil, errors.New("golem: partitioning requires a positive finite CellSize")
	}
	s := newRuntime(cfg)
	g := &Gateway{root: s, partition: p, audiences: new(audienceIndex)}
	s.gateway = g
	g.snapshots.stop = make(chan struct{})
	for id := range p.regions {
		local := newRuntime(s.config)
		local.gateway = g
		local.World = s.World
		w := &Worker{Server: local, id: WorkerID(id), partition: p,

			audience:      new(audiencePass),
			streamWakes:   golemnet.StreamWakes{UntilFlush: true},
			localSessions: make(map[int64]*sessionRoute), inbox: newReplicaQueue(),
			outboxes: make([]replicaOutbox, len(p.regions)),
			replicas: make(map[int64]*replica), published: make(map[int64]*publication),

			outgoing:     make(map[int64]*handoff),
			paths:        make(map[int64]*NavAgent),
			restoreKnown: make(map[int64]map[int64]struct{}),
		}
		w.reach = p.reach(w.id)
		local.worker = w
		g.workers = append(g.workers, w)
	}
	g.attach(c.Connect)
	for _, w := range g.workers {
		w.listener = g.listener
	}
	return s, nil
}

func (s *Server) requireLocal() {
	if s.Partitioned() && s.worker == nil {
		panic(ErrPartitioned)
	}
}
func (s *Server) checkFOI(radius, margin float64) error {
	if !s.Partitioned() {
		return nil
	}
	if s.worker == nil {
		return ErrPartitioned
	}
	if !(radius >= 0 && margin >= 0 && radius+margin <= s.gateway.partition.margin) {
		return fmt.Errorf("golem: invalid FOI, require radius + margin (%g) <= WorkerFOI (%g)", radius+margin, s.gateway.partition.margin)
	}
	return nil
}

// AssignFOI validates coverage before changing the current subscription.
func (w *Worker) AssignFOI(sid, id int64, radius, margin float64) error {
	if err := w.checkFOI(radius, margin); err != nil {
		return err
	}
	w.Server.AssignFOI(sid, id, radius, margin)
	return nil
}

// Every solver, navigation instance and layer table has a single tick owner.
// Checking here also covers backends installed after Worker construction.
func (g *Gateway) validateWorkers() error {
	for i, w := range g.workers {
		if err := w.validateBackends(); err != nil {
			return err
		}
		for _, other := range g.workers[:i] {
			for _, get := range []func(*spaceRuntime) any{physicsWorldOf, surfaceBackendOf, navBackendOf, collisionOf, collision3DOf, layersOf, layers3DOf, layersBackendOf, layers3DBackendOf} {
				if sameService(get(&w.space0), get(&other.space0)) {
					return fmt.Errorf("golem: Workers %d and %d share a mutable backend", i, other.id)
				}
			}
		}
	}
	return nil
}

// Each slot accepts one entire tick loop. A failed setup must release all
// threads before falling back, so loops never start with partial placement.
type workerThreads struct {
	slots   []chan func()
	release func()
}

func (s *Server) runSimulations(ctx context.Context) (result error) {
	for _, w := range s.gateway.workers {
		w.progress.started.Store(time.Since(healthOrigin).Nanoseconds())
	}
	var threads *workerThreads
	if s.config.DedicatedWorkerCores || len(s.config.WorkerCPUs) != 0 {
		var err error
		threads, err = dedicateWorkerCores(len(s.gateway.workers), s.config.WorkerCPUs)
		if err != nil {
			log.Printf("golem: dedicated Worker cores unavailable, using normal scheduling: %v", err)
		} else {
			defer threads.release()
		}
	}
	if !s.Partitioned() {
		if threads != nil {
			result := make(chan error, 1)
			threads.slots[0] <- func() { result <- s.runLoop(ctx) }
			return <-result
		}
		return s.runLoop(ctx)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g := s.gateway
	for _, w := range g.workers {
		local := w.Server
		local.lifeMu.Lock()
		local.startTaskPool(ctx)
		local.life = lifecycleRunning
		if n := local.space0.navigation; n != nil {
			n.start(ctx)
		}
		local.lifeMu.Unlock()
		defer local.finalizeLifecycle()
	}
	defer func() {
		g.shutdown()
		for _, w := range g.workers {
			if w.fault != nil && (result == nil || errors.Is(result, context.Canceled) || errors.Is(result, context.DeadlineExceeded)) {
				result = w.fault
			}
		}
	}()
	// Resolve waiting captures before a Worker pool can join a task waiting on one.
	defer g.snapshots.writers.Wait()
	defer s.markLifecycleStopping()
	results := make(chan error, len(g.workers))
	interval := time.Second / time.Duration(s.config.TickRate)
	start := time.Now()
	if s.config.SendMovementSamples {
		// Publish a full-width anchor before any Worker can send a timed batch.
		s.tick = 1
		s.beginServerTick()
	}
	for i, w := range g.workers {
		if s.config.SendMovementSamples {
			w.movementEpoch = start
		}
		run := func() { results <- w.run(ctx) }
		if threads != nil {
			threads.slots[i] <- run
		} else {
			go run()
		}
	}
	clock := time.NewTicker(interval)
	defer clock.Stop()
	var first error
	var heartbeat uint64
	for left := len(g.workers); left > 0; {
		select {
		case <-clock.C:
			tick := uint64(time.Since(start)/interval) + 1
			s.tick = tick
			s.beginServerTick()
			if sec := tick / uint64(s.config.TickRate); sec != heartbeat && s.config.SendServerTicks {
				s.listener.StampSessions()
				heartbeat = sec
			}
		case err := <-results:
			s.markLifecycleStopping()
			if first == nil || errors.Is(first, context.Canceled) {
				first = err
			}
			cancel()
			left--
		}
	}
	return first
}

func (w *Worker) run(ctx context.Context) error {
	interval := time.Second / time.Duration(w.config.TickRate)
	// Spread initial ticks across one period to avoid simultaneous network bursts.
	phase := min(interval, 50*time.Millisecond) * time.Duration(w.id) / time.Duration(len(w.gateway.workers))
	start := w.movementEpoch
	if start.IsZero() {
		start = time.Now()
	}
	deadline := start.Add(interval + phase)
	ticker := time.NewTimer(time.Until(deadline))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Coalesce missed periods like time.Ticker. A long step leaves
			// at most one tick due immediately, never a backlog to replay.
			if lag := time.Since(deadline); lag >= interval {
				deadline = deadline.Add(lag / interval * interval)
			}
			if w.config.SendMovementSamples {
				// Phase stays below one period. Coalesced periods advance the
				// sample clock by their actual number, independently of dispatch lag.
				w.movementStep.Store(uint64(deadline.Sub(start)/interval) + 1)
			}
			err := w.step(interval.Seconds(), interval)
			deadline = deadline.Add(interval)
			ticker.Reset(time.Until(deadline))
			if err != nil {
				return err
			}
		}
	}
}

// Only local sessions can join this tick's event wakes. Traffic for a
// neighbouring Worker must progress even if this Worker stalls.
func (w *Worker) finishEventWakes() {
	w.sessionMu.Lock()
	if w.collectEvents {
		w.collectEvents = false
		w.eventWakes.Flush()
	}
	w.sessionMu.Unlock()
}

func (w *Worker) step(dt float64, interval time.Duration) error {
	s := w.Server
	start := time.Now()
	if w.fault != nil {
		return w.fault
	}
	s.tick++
	s.replicationTick.Store(s.tick)
	if w.partition == nil {
		s.beginServerTick()
	} else {
		defer w.streamWakes.Flush() // error and panic paths
		defer w.streamPass.cancel()
		w.sessionMu.Lock()
		w.eventWakes.UntilFlush = true
		w.collectEvents = true
		w.sessionMu.Unlock()
		defer w.finishEventWakes()
		w.settleEntities(false)
		if w.fault != nil {
			return w.fault
		}
		if err := w.receiveReplicas(); err != nil {
			return err
		}
	}
	if w.partition != nil {
		w.settleSessions(false)
		w.drainArrivals(interval)
		if w.fault != nil {
			return w.fault
		}
	}
	if len(w.teleports) > 0 {
		w.drainTeleports()
		if w.fault != nil {
			return w.fault
		}
	}
	for _, fn := range s.onTickStart {
		fn(s.tick)
	}
	if err := s.drainPhysics(); err != nil {
		return err
	}

	s.drainAsyncCallbacks()
	s.drainMessages()
	w.drainRequests()
	s.prepareNavigation()

	s.reg.TickAll(dt)

	if s.onTick != nil {
		s.onTick(dt, s)
	}
	if err := s.stepSpaces(dt); err != nil {
		return err
	}

	s.stepCollision(dt)

	s.reconcileNavigation()
	// Freeze after replica intake and simulation. The parent clock may advance
	// independently while a partitioned Worker packs or queues the batch.
	s.movementBatch = s.MovementTick()
	if !w.movementEpoch.IsZero() {
		// A neighbour can publish a later step during a slow simulation.
		// Use the common epoch at freeze time so every received sample fits.
		s.movementBatch = max(s.movementBatch, uint64(time.Since(w.movementEpoch)/interval)+1)
	}
	if s.interest != nil {
		if err := s.runInterestTick(); err != nil {
			return err
		}
	} else {
		if err := s.runBroadcastTick(); err != nil {
			return err
		}
	}

	if w.partition == nil {
		s.sendServerTickHeartbeats()
	} else {
		// Commit queue entries synchronously, but let publication finish
		// before waking network writers to compete with other simulations.
		err := w.publishWithStreams()
		w.finishEventWakes()
		w.streamWakes.Flush()
		if err != nil {
			return err
		}
	}
	if w.fault != nil {
		return w.fault
	}
	// Close a ready cut before starting new departures. Queued groups are
	// still active, so this avoids manufacturing extra work for the drain.
	if w.partition != nil || w.gateway.snapshots.hooked {
		w.capturePendingSnapshot()
	} else {
		s.drainSnapshotRequests()
	}
	if w.partition != nil && !w.gateway.root.messagesStopped.Load() {
		w.publishSessions()
		w.publishDepartures()
		if w.fault != nil {
			return w.fault
		}
	}

	wall := time.Since(start)
	s.tickStats.record(s.tick, wall, interval, s.config.TickRate)
	for _, fn := range s.onTickEnd {
		fn(s.tick, wall)
	}
	w.progress.record(s.tick)
	return nil
}

func entityPoint(e Entity) Point {
	if sp, ok := e.(registry.Spatial3DEntity); ok {
		x, _, z := sp.Position3D()
		return Point{float64(x), float64(z)}
	}
	x, y := e.Position()
	return Point{float64(x), float64(y)}
}

type authority struct {
	transit              *migration // non-nil replaces worker while this lifetime is suspended
	worker               *Worker
	generation, lifetime uint64
	landing              Point
	revoked              *authorityFence
	control              *playerControl // shared across generations of this lifetime
}

// AuthorityGeneration captures a fence for asynchronous work on an entity.
// A zero generation means this Worker has no current authority.
func (w *Worker) AuthorityGeneration(id int64) uint64 {
	if w.partition == nil {
		v, _ := w.reg.Incarnation(id)
		return v
	}
	if a := w.gateway.authority(id); a.ownedBy(w) {
		return a.generation
	}
	return 0
}

func (g *Gateway) authority(id int64) authority {
	a, _ := g.owners.Load(id)
	if a == nil {
		return authority{}
	}
	if pending, ok := a.(*authorityChange); ok {
		if !pending.previous.revoked.Load() {
			return pending.previous
		}
		return pending.next
	}
	return a.(authority)
}

func (w *Worker) claim(id int64) error {
	if err := w.reserveAuthority(id); err != nil {
		return err
	}
	g := w.gateway
	if c := g.snapshots.active.Load(); c != nil {
		c.checkReuse(w, id)
	}
	g.advanceEntityCounter(id)
	return nil
}

func (w *Worker) reserveAuthority(id int64) error {
	if id <= 0 {
		return fmt.Errorf("golem: invalid entity ID %d", id)
	}
	g := w.gateway
	if r := w.replicas[id]; r != nil && r.revoked.Load() && w.gateway.authority(id).lifetime == 0 {
		if err := w.dropReplica(id, true); err != nil {
			return err
		}
	}
	if _, exists := w.reg.Get(id); exists {
		return fmt.Errorf("golem: entity ID %d is already present", id)
	}
	w.retireObsolete(id)
	if w.fault != nil {
		return w.fault
	}
	v := g.version.Add(1)
	if _, exists := g.owners.LoadOrStore(id, authority{
		worker: w, generation: v, lifetime: v, revoked: new(authorityFence), control: new(playerControl),
	}); exists {
		return fmt.Errorf("golem: duplicate entity ID %d", id)
	}
	return nil
}

func (g *Gateway) advanceEntityCounter(id int64) {
	for n := atomic.LoadInt64(&g.root.idCounter); id > n && !atomic.CompareAndSwapInt64(&g.root.idCounter, n, id); n = atomic.LoadInt64(&g.root.idCounter) {
	}
}
