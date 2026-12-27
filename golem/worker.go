package golem

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	"github.com/demiurgos-hub/golem-engine/golem/interest"
	net "github.com/demiurgos-hub/golem-engine/golem/net"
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
	triggerPairs         map[[2]int64]struct{}
	solidPairs           map[[2]int64]struct{}
	tick                 uint64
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
	scratch   []Entity
	id        WorkerID
	partition *Partitioner
	// Transfers claim both execution slots between frames. Never wait on a peer.
	gate           sync.Mutex
	sessionMu      sync.RWMutex // writers run in the Worker's execution slot
	localSessions  map[int64]*sessionRoute
	ordered        []net.SessionEntry // localSessions by ascending session ID
	reach          interest.Reach     // tells which positions concern peers
	inbox          replicaTransport
	replicas       map[int64]*replica
	published      map[int64]*publication
	samples        []sample // unused rest of the current block
	encodings      []byte   // tail of the current chunk of published encodings
	departed       []uint64 // each Worker's departures at the last receive pass
	out            []outbox
	stateWakes     net.StreamWakes
	eventWakes     net.TickWakes
	transfers      chan *handoff
	pending        map[*handoff]bool
	outgoing       map[int64]*handoff
	paths          map[int64]*NavAgent
	restoreKnown   map[int64]map[int64]struct{}
	arrivedExits   map[int64]map[int64]uint64 // this pass's arrivals: exit revisions by entity
	admission      func(int64, Point) error
	fault          error
	requests       chan *request
	retryRequests  []*request
	arrive, depart func(Entity, WorkerID)
	counters       workerCounters

	// Network goroutines write these on every input. Keep them off the cache
	// lines that the tick reads.
	_              [64]byte
	readyMu        sync.Mutex
	ready, drained []*sessionRoute // routes with undelivered ingress
	_              [64]byte
	departures     atomic.Uint64 // published entities transferred away or deleted
	_              [64]byte
}

// WorkerStats reports cumulative inter-Worker traffic and authority changes.
type WorkerStats struct {
	MaxHandoff                                       time.Duration
	Transfers, Rejected, Updates, Coalesced, Retries uint64
	Pending                                          int
	LastHandoff                                      time.Duration
}
type workerCounters struct {
	waiting                                          atomic.Int64
	transfers, rejected, updates, coalesced, retries atomic.Uint64
	latency, longest                                 atomic.Int64
}

// Stats samples this Worker's counters without reading live game state.
func (w *Worker) Stats() WorkerStats {
	c := &w.counters
	return WorkerStats{
		Transfers: c.transfers.Load(), Rejected: c.rejected.Load(),
		Updates: c.updates.Load(), Coalesced: c.coalesced.Load(), Retries: c.retries.Load(),
		Pending:     len(w.transfers) + int(c.waiting.Load()),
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

// OnDeparture registers cleanup of local indexes at a committed handoff.
func (w *Worker) OnDeparture(fn func(Entity, WorkerID)) { w.depart = fn }

// OnArrival registers setup of local indexes after a committed handoff.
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
	g := &Gateway{root: s, partition: p}
	s.gateway = g
	for id := range p.regions {
		local := newRuntime(s.config)
		local.gateway = g
		local.World = s.World
		w := &Worker{Server: local, id: WorkerID(id), partition: p,
			localSessions: make(map[int64]*sessionRoute), inbox: newReplicaQueue(),
			replicas: make(map[int64]*replica), published: make(map[int64]*publication),
			transfers:    make(chan *handoff, 1024),
			pending:      make(map[*handoff]bool),
			outgoing:     make(map[int64]*handoff),
			paths:        make(map[int64]*NavAgent),
			restoreKnown: make(map[int64]map[int64]struct{}),
			requests:     make(chan *request, 4096),
			reach:        p.reach(WorkerID(id)),
		}
		local.worker = w
		local.interest.TrackPresence()
		g.workers = append(g.workers, w)
	}
	g.attach(c.Connect)
	for _, w := range g.workers {
		w.out = make([]outbox, len(g.workers))
		w.departed = make([]uint64, len(g.workers))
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

func (s *Server) runSimulations(ctx context.Context) error {
	if !s.Partitioned() {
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
	defer g.shutdown()
	results := make(chan error, len(g.workers))
	for _, w := range g.workers {
		go func() { results <- w.run(ctx) }()
	}
	interval := time.Second / time.Duration(s.config.TickRate)
	start := time.Now()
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
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	retry := time.NewTicker(max(time.Nanosecond, interval/3))
	defer retry.Stop()
	for {
		var offers <-chan *handoff
		if len(w.pending) < cap(w.transfers) {
			offers = w.transfers
		}
		select {
		case <-retry.C:
			if len(w.pending) > 0 {
				w.gate.Lock()
				w.acceptPending()
				w.gate.Unlock()
			}
		case <-ctx.Done():
			return ctx.Err()
		case h := <-offers:
			w.gate.Lock()
			w.pending[h] = true
			w.counters.waiting.Store(int64(len(w.pending)))
			w.acceptPending()
			w.gate.Unlock()
		case <-ticker.C:
			w.gate.Lock()
			w.acceptPending()
			err := w.step(interval.Seconds(), interval)
			w.gate.Unlock()
			if err != nil {
				return err
			}
		}
	}
}

func (w *Worker) step(dt float64, interval time.Duration) error {
	s := w.Server
	start := time.Now()
	if w.fault != nil {
		return w.fault
	}
	s.tick++
	if w.partition == nil {
		s.beginServerTick()
	} else {
		w.stateWakes.Hold = true
		w.eventWakes.Begin()
		defer w.releaseWriters() // On errors and panics.
		if err := w.receiveReplicas(); err != nil {
			return err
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
	if w.partition != nil {
		w.drainRequests()
	}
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
	} else if err := w.publish(); err != nil {
		return err
	}
	s.drainSnapshotRequests()
	if w.partition != nil {
		w.releaseWriters()
	}

	wall := time.Since(start)
	s.tickStats.record(s.tick, wall, interval, s.config.TickRate)
	for _, fn := range s.onTickEnd {
		fn(s.tick, wall)
	}
	return nil
}

// releaseWriters starts the network writers this tick made ready. Parked until
// here, they stay clear of the simulations of all aligned Workers.
func (w *Worker) releaseWriters() {
	w.stateWakes.Flush()
	w.eventWakes.End()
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
	worker               *Worker
	generation, lifetime uint64
	landing              Point
}

// authorityCell is the directory entry of one entity lifetime. Publishers and
// replicas keep the cell, so following an entity takes no directory lookup.
// Each stored value is immutable. Deletion leaves a value without a Worker,
// and a reused ID gets another cell.
type authorityCell struct{ atomic.Pointer[authority] }

var retiredAuthority authority

// AuthorityGeneration captures a fence for asynchronous work on an entity.
// A zero generation means this Worker has no current authority.
func (w *Worker) AuthorityGeneration(id int64) uint64 {
	if w.partition == nil {
		v, _ := w.reg.Incarnation(id)
		return v
	}
	if a := w.gateway.authority(id); a.worker == w {
		return a.generation
	}
	return 0
}

func (g *Gateway) authority(id int64) authority {
	if c := g.authorityCell(id); c != nil {
		return *c.Load()
	}
	return authority{}
}

func (g *Gateway) authorityCell(id int64) *authorityCell {
	c, _ := g.owners.Load(id)
	if c == nil {
		return nil
	}
	return c.(*authorityCell)
}

// release ends an entity's lifetime for every holder of its cell.
func (g *Gateway) release(id int64) {
	if c, ok := g.owners.LoadAndDelete(id); ok {
		c.(*authorityCell).Store(&retiredAuthority)
	}
}

func (w *Worker) claim(id int64) error {
	if id <= 0 {
		return fmt.Errorf("golem: invalid entity ID %d", id)
	}
	g := w.gateway
	if _, exists := w.reg.Get(id); exists {
		return fmt.Errorf("golem: entity ID %d is already present", id)
	}
	v := g.version.Add(1)
	cell := &authorityCell{}
	cell.Store(&authority{worker: w, generation: v, lifetime: v})
	if _, exists := g.owners.LoadOrStore(id, cell); exists {
		return fmt.Errorf("golem: duplicate entity ID %d", id)
	}
	for n := atomic.LoadInt64(&g.root.idCounter); id > n && !atomic.CompareAndSwapInt64(&g.root.idCounter, n, id); n = atomic.LoadInt64(&g.root.idCounter) {
	}
	return nil
}
