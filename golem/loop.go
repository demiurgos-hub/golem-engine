package golem

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	"github.com/demiurgos-hub/golem-engine/golem/interest"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
	"github.com/demiurgos-hub/golem-engine/golem/visibility"
	"github.com/demiurgos-hub/golem-engine/golem/world"
	"github.com/demiurgos-hub/quic-go"
	"github.com/demiurgos-hub/quic-go/http3"
	"github.com/demiurgos-hub/webtransport-go"

	"github.com/alitto/pond/v2"
	"github.com/demiurgos-hub/golem-engine/golem/collision"
)

// msgKind identifies the type of a queued session event.
type msgKind uint8

const (
	msgConnect           msgKind = 0
	msgMessage           msgKind = 1
	msgDatagram          msgKind = 2
	msgReliableUnordered msgKind = 3
	msgReliableOrdered   msgKind = 4
	msgDisconnect        msgKind = 6
	msgUpgradeAbandoned  msgKind = 7
)

// lifecycle reports whether the event starts or ends a session's life in the
// game: such events are never dropped from the queue.
func (k msgKind) lifecycle() bool {
	return k == msgConnect || k == msgDisconnect || k == msgUpgradeAbandoned
}

// pendingMsg is a session event queued from a connection goroutine to be
// dispatched on the tick goroutine.
type pendingMsg struct {
	kind        msgKind
	sess        *Session
	data        []byte
	upgradeData any // msgUpgradeAbandoned: what OnUpgrade returned
}

const msgQueueCap = 4096

// maxSessionReservations bounds the session requests and sessions that can
// hold a lifecycle reservation at once: one per request from admission until
// the tick delivers its disconnect or abandoned upgrade. Requests beyond it
// get HTTP 503 before OnUpgrade. Partitioned servers multiply the budget by
// their Worker count, so the lifecycle events waiting in the
// overflow stay bounded (two per reservation) even while the tick stalls.
const maxSessionReservations = 16384

// msgRetainCap is the capacity the queue's scratch slices keep after a drain;
// a burst that grew them further is released.
const msgRetainCap = msgQueueCap

// StateUpdateLane selects the transport lane used for incremental entity
// updates during integrated networking.
type StateUpdateLane string

const (
	// StateUpdateLaneStream keeps incremental entity updates on the reliable
	// stream path.
	StateUpdateLaneStream StateUpdateLane = "stream"
	// StateUpdateLaneDatagram sends incremental entity updates over
	// state-aware WebTransport datagrams that rebase lost fields to current values.
	// Record order and packet grouping can vary across ticks and recipients.
	StateUpdateLaneDatagram StateUpdateLane = "datagram"
)

// ServerConfig holds configuration for the game server.
type ServerConfig struct {
	// DedicatedWorkerCores asks Linux to reserve one physical core per tick
	// loop within this process. Use one Server per process. Other threads
	// share the remaining cores. Allow at least one Go execution slot for
	// background work in addition to the Workers. If the background mask
	// could cause Go to reduce GOMAXPROCS, Run logs why and uses ordinary
	// scheduling. To fix parallelism, launch with an explicit GOMAXPROCS
	// or GODEBUG=updatemaxprocs=0. Placement is off by default.
	DedicatedWorkerCores bool
	// WorkerCPUs enables dedicated cores with explicit logical CPU IDs in
	// Worker order. Each must belong to a different allowed physical core.
	// Leave empty for automatic selection with DedicatedWorkerCores.
	WorkerCPUs        []int
	TickRate          int                // ticks per second (default: 20)
	Addr              string             // listen address (e.g. ":8080" or ":4433"); enables integrated networking when set
	Path              string             // transport endpoint path (default: "/ws" or "/wt")
	Transport         golemnet.Transport // integrated transport kind (default: golem.TransportWebTransport)
	TLSCertFile       string             // PEM certificate file used by WebTransport / HTTP3
	TLSKeyFile        string             // PEM private key file used by WebTransport / HTTP3
	DevSelfSignedCert bool               // generate a short-lived self-signed certificate for WebTransport when no files are configured
	// TLSReloadInterval, when positive, makes the integrated WebTransport
	// listener check TLSCertFile and TLSKeyFile every interval and reload the
	// pair when either file's size or modification time changed (see
	// Server.ReloadTLSCertificate). Failed reloads are logged and retried on
	// the next tick while the previous certificate keeps serving. Zero (the
	// default) disables polling.
	TLSReloadInterval time.Duration
	// WebTransportAllowedOrigins lists exact browser origins allowed to
	// connect, e.g. "https://game.example.com:8080". Despite its name it
	// applies to both browser transports: the WebTransport endpoint and the
	// WebSocket endpoint (primary or fallback). Same-origin requests, requests
	// without an Origin header and loopback-to-loopback WebSocket requests do
	// not need an entry.
	WebTransportAllowedOrigins []string
	// WebTransportAllowSameHostOrigin allows origins whose hostname matches
	// the request host, regardless of port. WebTransport requires an HTTPS
	// origin; the WebSocket endpoint accepts any scheme.
	WebTransportAllowSameHostOrigin bool
	// WebTransportSocketCount sets how many UDP sockets share the integrated
	// WebTransport port. Zero selects four on Linux, capped at GOMAXPROCS,
	// and one elsewhere. Set one to disable sharing. Explicit positive counts
	// bypass the CPU cap on Linux. Other platforms warn and use one socket
	// when asked for more. A negative count fails WebTransport startup.
	WebTransportSocketCount int
	StaticDir               string          // directory of static files served over HTTP (optional)
	MapDir                  string          // directory of map files served at /maps/ over HTTP (optional)
	CellSize                float64         // spatial hash cell size; >0 enables interest management
	StateUpdateLane         StateUpdateLane // incremental entity update transport lane (default: datagram)
	// LogReplicationStats emits a log line about once per second with batched
	// state-update counts, wire message counts, and registry delta flush size
	// for the latest replication pass (reliable stream vs datagrams). A
	// partitioned Server logs one combined report and one listener backlog.
	// The environment variable GOLEM_LOG_REPLICATION_STATS=1 (or "true", case
	// insensitive) also turns this on for quick debugging without recompiling.
	LogReplicationStats bool
	// SendServerTicks sends each session the server tick and tick rate: the
	// first reliable stream message a session gets in a tick starts with a
	// ServerTick frame (ServerMessage field 7, a few bytes) for that tick,
	// whatever queued the message (the connect snapshot, replication, world
	// data, stream events, Send) and on whichever goroutine, and once per second each session that
	// got nothing on the stream in that tick receives the frame alone. Every
	// stream message therefore follows the ServerTick of the tick it was
	// queued in (between ticks, of the tick that began last). Go, JavaScript
	// and Unity estimate the server clock from these messages. Negotiated
	// movement datagrams also advance it. WireTick reads this clock across
	// all Workers. Clients that predate field 7 skip the frame.
	SendServerTicks bool

	// SendMovementSamples enables timing for generated movement_sample groups
	// and implies SendServerTicks. Compact timing requires a capable client.
	SendMovementSamples bool
	// WorldSnapshotExclude lists world data names omitted from the connect
	// snapshot. Entries remain in Server.World; callers own on-demand delivery
	// (typically via SendWorldData / SendStoredWorldData). NewServer copies and
	// normalizes the slice (drops empties/duplicates) so later caller mutation
	// cannot race with snapshot reads. Large embedded maps can exceed the
	// 256 KiB reliable frame cap — prefer map_url for oversized payloads.
	WorldSnapshotExclude []string
	// PostQueueCapacity is the bounded capacity of the tick-safe Post queue
	// (default 1024). Zero selects the default; negative values panic in
	// NewServer. A full queue causes Post to return ErrPostQueueFull without
	// blocking. Depth is visible as TaskStats.QueuedPosts (approximate).
	PostQueueCapacity int
	// AsyncCallbacksPerTick caps how many task-completion and Post callbacks
	// run each tick combined (default 256). Drain is round-robin that starts
	// with a completion on the first drain and persists preference across
	// ticks. Excess remain queued for later ticks. Zero selects the default;
	// negative values panic in NewServer.
	AsyncCallbacksPerTick int
	// TaskWorkers is the maximum Pond worker concurrency for SubmitTask
	// (default 4). Zero selects the default; negative values panic in NewServer.
	// Live concurrency is visible as TaskStats.RunningTasks (approximate).
	TaskWorkers int
	// TaskQueueCapacity is the bounded Pond task-queue capacity for SubmitTask
	// (default 256). Zero selects the default; negative values panic in
	// NewServer. A full queue causes SubmitTask to return ErrTaskQueueFull
	// without blocking. Depth is visible as TaskStats.QueuedTasks (approximate).
	TaskQueueCapacity int
	// TaskCompletionQueueCapacity is the bounded capacity of the independent
	// worker→tick completion queue (default 256). Zero selects the default;
	// negative values panic in NewServer. When full, finished workers apply
	// backpressure until capacity frees or the run context ends. Depth is
	// visible as TaskStats.QueuedCompletions (approximate).
	TaskCompletionQueueCapacity int
	// ReuseSnapshotRecords makes entity snapshot captures (SaveSnapshot,
	// SaveSnapshotOnTick, CaptureSnapshot, CaptureSnapshotOnTick and
	// SaveContentSnapshot) keep the encoded state of each entity that opts in
	// and reuse it while the entity's StateRevision is unchanged (see
	// snapshot.RecordCache), so a capture of a large, mostly unchanged world
	// calls FullUpdate only for the entities that changed. Generated entities
	// opt in per type with snapshot_reuse in the entity schema; every other
	// entity is encoded at every capture. The snapshot content is the same as
	// without it. It costs one copy of every reused state in memory. Off by
	// default.
	ReuseSnapshotRecords bool

	// SnapshotCaptureTimeout bounds live preparation and capture with game
	// hooks, independent of Worker progress. Zero selects ten seconds.
	SnapshotCaptureTimeout time.Duration
}

// TickFunc is the signature for the user's per-tick game logic callback.
// dt is the fixed time step in seconds; s is the server (entities, world, networking).
type TickFunc func(dt float64, s *Server)

// UpdateFunc is called after each tick with all serialized entity updates
// (spawns, deltas, and removals combined) before auto-broadcast.
type UpdateFunc func(updates [][]byte)

// ContactFunc is called after each collision step with all contacts detected
// in that tick, merged across spaces in ascending space order. It is only
// invoked when at least one contact was found.
type ContactFunc func(contacts []collision.Contact)

// Contact3DFunc is called after each 3D collision step with contacts detected
// in that tick, merged across spaces in ascending space order. It is only
// invoked when at least one contact was found.
type Contact3DFunc func(contacts []collision3d.Contact)

// RemovalSerializer converts a removed entity ID and revision into a serialized
// EntityUpdate message. Provided by generated code (e.g. synced.MarshalEntityRemoved).
type RemovalSerializer func(entityID int64, revision uint64) ([]byte, error)

type sessionEventualFeedback struct {
	sessionID int64
	delivery  golemnet.EventualStateDelivery
}

const eventualFeedbackRetainCap = 16384

// Server runs the core game loop and, when Addr is configured, an integrated
// transport server for client connections.
type Server struct {
	movementCovers       map[int64]movementCover // reused only for overlapping transmissions
	movementViews        map[int64]movementView  // tick-owned, follows the session
	movementDeliveries   []movementDelivery
	resetBatch           movementResetBatch
	gateway              *Gateway
	worker               *Worker
	idCounter            int64 // atomically incremented; 0 is reserved as "unassigned"
	reg                  *registry.Registry
	World                *world.Store
	worldSnapshotExclude map[string]struct{} // WorldSnapshotExclude names; immutable after NewServer
	spaceWorldMu         sync.RWMutex
	spaceWorlds          map[SpaceID]*world.Store // per-space world stores (spaceWorldMu)
	spaceWorldsUsed      atomic.Bool              // set once any per-space store exists
	config               ServerConfig
	listener             *golemnet.Listener
	interest             *interest.Manager
	visibility           *visibility.Manager
	retiredGroups        map[int64]struct{}           // group assignments awaiting deletion cleanup (interestMu)
	broadcastKnown       map[int64]map[int64]struct{} // sessionID → known entity IDs (broadcast mode)
	ownershipRefresh     map[int64]ownershipRefresh   // entityID → coalesced ownership confidentiality transition
	sessionSpaceExplicit map[int64]SpaceID            // SetSessionSpace spaces (non-zero; interestMu)
	sessionSpaceKept     map[int64]SpaceID            // last space of a session's deleted avatar (non-zero; interestMu)
	sentSpace            map[int64]SpaceID            // spaces announced to clients (non-zero; interestMu)
	spaceTransitionSeq   map[int64]uint64             // last space transition counter per session (interestMu)
	spaceAckPending      map[int64]uint64             // latest transition awaiting SpaceAck per session (interestMu)
	spaceAnnouncing      map[int64]SpaceID            // old announced space of planned, unsent transitions (interestMu)
	foiOrphanKnown       map[int64]map[int64]uint64   // RemoveFOI known sets: entity ID → revision (interestMu)
	closedSessions       map[int64]struct{}           // sessions cleaned up on disconnect that the listener may still list (interestMu)
	workerSimulation
	onUpgradeAbandoned func(data any)
	upgradeHooked      bool // OnUpgrade set: undelivered connects count as abandoned upgrades
	msgQueue           chan pendingMsg
	// msgMu orders enqueue and take. Lifecycle events that find msgQueue full
	// wait in msgOverflow instead of being dropped; while it holds any, every
	// later event goes there too (or is dropped, if not lifecycle), so the
	// channel always holds the older events.
	msgMu       sync.Mutex
	msgOverflow []pendingMsg
	msgScratch  []pendingMsg
	// sessionReservations counts admitted requests whose disconnect or
	// abandoned upgrade has not been delivered yet (under msgMu).
	sessionReservations int
	// msgPending is the undispatched rest of the batch drainMessages is
	// dispatching, so a hook that panics does not lose it: Run's
	// finishSessionEvents reads it first. Tick goroutine only.
	msgPending            []pendingMsg
	replicationScratch    replicationScratch
	eventualScratch       eventualStateSendScratch
	refreshReady          bool // a receipt unblocked the next ordered marker
	eventualTrackers      map[int64]*eventualStateTracker
	eventualDirtyTrackers map[int64]*eventualStateTracker
	eventualRemoved       map[int64]uint64
	eventualCache         eventualStateTickCache
	nextEventualToken     uint64

	// Eventual-state ACK/loss feedback waiting for the next drainMessages,
	// kept outside msgQueue so ACKs never contend with gameplay commands or
	// drop under burst load. eventualFeedbackQueued follows spaceAckQueued.
	eventualFeedbackMu     sync.Mutex
	eventualFeedbackInbox  []sessionEventualFeedback
	eventualFeedbackSpare  []sessionEventualFeedback
	eventualFeedbackQueued atomic.Bool

	// Reused tick-only interest replication scratch (zero allocations per tick).
	diffArena          interest.DiffArena
	tickDiffs          map[int64]*interest.Diff
	flushResult        registry.FlushResult
	flushedMeta        []registry.FlushedDeltaMeta
	flushedCompactMeta []registry.FlushedCompactMeta
	sessionEntries     []golemnet.SessionEntry
	spawnGen           []uint32
	slotHot            []registry.SlotDeltaHot
	slotOwner          []registry.SlotDeltaOwner
	slotCompactHot     []registry.SlotCompactHot
	slotCompactOwner   []registry.SlotCompactOwner
	deltaTickGen       uint32
	compactTickGen     uint32
	movementBatch      uint64 // immutable wire time throughout the current replication pass
	slabFree           chan *tickSlab

	// SpaceAcks waiting for the tick: the latest acknowledged transition per
	// session, kept outside msgQueue so none is ever dropped. spaceAckQueued
	// is set under spaceAckMu after an insert and cleared by the take, so a
	// quiet tick checks it without taking the lock.
	spaceAckMu     sync.Mutex
	spaceAckInbox  map[int64]uint64
	spaceAckQueued atomic.Bool

	// Space change preparations (space_prepare.go). eventLaneMu orders
	// PrepareSpaceChange with refreshEventLane, the only code that moves a
	// session's events back to their datagram lanes; lock order eventLaneMu
	// before interestMu. spacePrepares, spaceLaneDirty and spacePrepareSeq are
	// guarded by interestMu; spacePreparesActive lets quiet ticks skip the
	// drain without a lock.
	eventLaneMu         sync.Mutex
	spacePrepares       map[int64][]*spacePrepare
	spaceLaneDirty      map[int64]struct{}
	spacePrepareSeq     uint64
	spacePreparesActive atomic.Bool

	// EntityResync requests waiting for the next replication pass: per
	// session, the IDs of known entities whose held compact records the
	// client evicted, kept outside msgQueue (entity_resync.go).
	// entityResyncQueued follows the spaceAckQueued protocol.
	entityResyncMu     sync.Mutex
	entityResyncInbox  map[int64]map[int64]struct{}
	entityResyncQueued atomic.Bool

	// Sessions holding their server events because their space may change
	// (space_events.go). The value records that an end-of-pass release kept
	// the session once because its switch was still unplanned. eventHoldMu is
	// a leaf lock: never take interestMu while holding it.
	eventHoldMu sync.Mutex
	eventHolds  map[int64]bool

	// Per-space service coordination (space_runtime.go, space_transfer.go).
	navigationBySpace map[SpaceID]*navigationService // non-zero spaces' navigation (lifeMu; written before Run)
	simulatingSpaces  bool                           // per-space step loop running with several runtimes
	collisionStepping bool                           // legacy collision phase, including its contact callbacks
	transferring      bool                           // MoveToSpace rebuild/commit in progress
	transferDeletes   []int64                        // DeleteEntity calls deferred until the transfer finishes
	// navReattachPending holds the entities whose transfer runs traversal-cancel
	// callbacks before reattaching their navigation; MoveToSpace rejects them.
	navReattachPending map[int64]struct{}

	// Avatar indexes (session ↔ entity). Protected by avatarMu; never hold
	// avatarMu while calling registry hooks or interest AssignFOI/RemoveFOI.
	avatarMu       sync.Mutex
	sessionAvatar  map[int64]int64 // sessionID → entityID (or avatarSpawnPending)
	avatarSession  map[int64]int64 // entityID → sessionID
	retainedAvatar map[int64]bool  // session ID, retain on disconnect
	exitAvatarView map[int64]bool  // interestMu, send exits even without another FOI

	// announceMu orders space-dependent sends with space transitions: a
	// transition holds it for writing while it queues its frames and clears
	// its announcement (queueSpaceTransition); world pushes,
	// SendStoredWorldData and Space.BroadcastServerEvent hold it for reading
	// across recipient (or value) selection and the enqueue. So a send from
	// any goroutine either lands before a session's transition frames, chosen
	// for its old space, or after them, chosen for its new space.
	// No game code runs under it: world data is serialized before the lock is
	// taken and worldStamp, compared under the lock, shows whether a value
	// changed in between (then the holder unlocks and serializes again).
	// Lock order: announceMu before interestMu. Never take it while holding
	// interestMu, eventHoldMu or a listener lock, and never nest read locks.
	announceMu sync.RWMutex
	// testHookWorldPushSelected, when set by tests, runs in PushWorldData
	// between recipient selection and the enqueue.
	testHookWorldPushSelected func()
	// testHookWorldFramesBuilt, when set by tests, runs in queueSpaceTransition
	// after the world frames are serialized and before announceMu is taken.
	testHookWorldFramesBuilt func()

	// interestMu guards interest.Manager, visibility.Manager, broadcastKnown and
	// the session space maps through Server APIs (AssignFOI, RemoveFOI,
	// visibility group ops, SessionsKnowing, session space APIs and moves,
	// UpdateGrid+ComputeDiffs, broadcast known-set updates).
	// Lock order with the registry: interestMu before the registry mutex.
	// Lock order with avatarMu: interestMu before avatarMu when both are needed.
	// Lock order with announceMu: announceMu before interestMu.
	// Never hold interestMu across network sends, FullUpdate, or registry hooks.
	// Visibility policy is point-in-time: mutations after a replication/snapshot
	// decision apply on the next pass via known-set enter/exit transitions.
	interestMu sync.Mutex

	replStatsMu         sync.Mutex
	replLastTick        uint64
	replDeltasFlushed   int
	replStreamBatched   int
	replStreamMsgs      int
	replDatagramBatched int
	replDatagramMsgs    int

	// lifeMu gates Run/Post/SubmitTask acceptance against the linearizable
	// lifecycle (created → running → stopping → stopped). Hold only across
	// state checks, non-blocking postQueue sends, snapshotRequests edits,
	// TrySubmitErr, and the SubmitTask start-gate open (accepted before worker
	// work); never across callback or work execution.
	lifeMu sync.Mutex
	// preRunCaptureMu keeps Run's first tick from overlapping a snapshot
	// capture taken on the caller before Run. SaveSnapshot,
	// SaveSnapshotOnTick and SaveContentSnapshot take RLock while still
	// holding lifeMu when they observe lifecycleCreated and release it after
	// their synchronous capture; Run takes and releases the write lock after
	// leaving lifeMu (never under it: FullUpdate is entity code that may
	// call Post) and before starting the listener and tick loop.
	preRunCaptureMu sync.RWMutex
	life            lifecycleState
	messagesStopped atomic.Bool // root lifeMu publishes stopping to independent Worker inboxes
	postQueue       chan func(*Server)
	completionQueue chan taskCompletion
	// snapshotRequests holds queued captures under lifeMu. The ordinary loop
	// drains plain requests directly. Mesh and hooked captures have a coordinator.
	// snapshotRequestsQueued is set under lifeMu after an append and cleared
	// whenever the list is taken or failed, so a tick without requests does
	// not take lifeMu.
	snapshotRestore        func(snapshot.Blocks) (func(), error)
	snapshotRequests       []snapshotRequest
	snapshotRequestsQueued atomic.Bool
	// snapshotRecords is the record cache of entity snapshot captures; nil
	// unless ServerConfig.ReuseSnapshotRecords.
	snapshotRecords *snapshot.RecordCache
	// asyncPreferCompletion is the cross-tick round-robin preference for
	// drainAsyncCallbacks. true means try a completion first; starts true so
	// the first drain is completion-first, then alternates across ticks.
	asyncPreferCompletion bool
	taskPool              pond.Pool
	runCtx                context.Context
	runCancel             context.CancelFunc

	// Golem-owned TaskStats cumulatives (see TaskStats / Server.TaskStats).
	tasksAccepted           atomic.Uint64
	tasksFinished           atomic.Uint64
	taskCompletionsExecuted atomic.Uint64
	tasksRejectedFull       atomic.Uint64
	tasksCancelled          atomic.Uint64
	taskPanics              atomic.Uint64
	postsAccepted           atomic.Uint64
	postsExecuted           atomic.Uint64
	postsRejectedFull       atomic.Uint64
}

// ReplicationStats is a snapshot of the most recently completed replication pass.
// Totals include all recipients. StreamWireMsgs counts reliable chunks at
// submission. It excludes tick stamps and does not measure completed writes.
type ReplicationStats struct {
	LastTick              uint64
	DeltasFlushed         int
	StreamBatchedFrames   int
	StreamWireMsgs        int
	DatagramBatchedFrames int
	DatagramWirePayloads  int
}

// newRuntime prepares a scoped simulation context.
// The internal Listener is always created so Handler() works regardless of
// whether Addr is set. When Addr is set, Run also starts the built-in
// transport server; otherwise only the tick loop runs and the game
// is expected to mount Handler() on its own router.
// When CellSize > 0, interest management is enabled and entity snapshots
// on connect are deferred to the interest system.
// Session lifecycle hooks (OnConnect, OnMessage, OnDisconnect) are queued
// from connection goroutines and dispatched on the tick goroutine.
func newRuntime(cfg ServerConfig) *Server {
	if cfg.SendMovementSamples {
		cfg.SendServerTicks = true
	}
	cfg.WorkerCPUs = slices.Clone(cfg.WorkerCPUs)
	if cfg.TickRate <= 0 {
		cfg.TickRate = 20
	}
	if envLogReplicationStats() {
		cfg.LogReplicationStats = true
	}
	cfg.Transport = normalizeServerTransport(cfg.Transport)
	cfg.StateUpdateLane = normalizeStateUpdateLane(cfg.StateUpdateLane)
	cfg.WorldSnapshotExclude = normalizeWorldSnapshotExclude(cfg.WorldSnapshotExclude)
	normalizeTaskConfig(&cfg)
	validateStateUpdateLane(cfg)
	s := &Server{
		reg:                   registry.NewRegistry(),
		World:                 world.NewStore(),
		worldSnapshotExclude:  worldSnapshotExcludeSet(cfg.WorldSnapshotExclude),
		config:                cfg,
		msgQueue:              make(chan pendingMsg, msgQueueCap),
		postQueue:             make(chan func(*Server), cfg.PostQueueCapacity),
		completionQueue:       make(chan taskCompletion, cfg.TaskCompletionQueueCapacity),
		asyncPreferCompletion: true,
		sessionAvatar:         make(map[int64]int64),
		avatarSession:         make(map[int64]int64),
		retainedAvatar:        make(map[int64]bool),
		exitAvatarView:        make(map[int64]bool),
		visibility:            visibility.NewManager(),
		broadcastKnown:        make(map[int64]map[int64]struct{}),
		sessionSpaceExplicit:  make(map[int64]SpaceID),
		sessionSpaceKept:      make(map[int64]SpaceID),
		sentSpace:             make(map[int64]SpaceID),
		spaceTransitionSeq:    make(map[int64]uint64),
		spaceAckPending:       make(map[int64]uint64),
		spaceAnnouncing:       make(map[int64]SpaceID),
		foiOrphanKnown:        make(map[int64]map[int64]uint64),
		closedSessions:        make(map[int64]struct{}),
	}
	if cfg.CellSize > 0 {
		s.interest = interest.NewManager(cfg.CellSize)
	}
	if cfg.ReuseSnapshotRecords {
		s.snapshotRecords = &snapshot.RecordCache{}
	}
	return s
}

// NewServer creates a single Worker with a private Gateway and unbounded region.
// Set Addr to serve the integrated endpoint, or mount Handler externally.
// CellSize > 0 enables interest management. Gameplay callbacks run on the tick.
func NewServer(cfg ServerConfig) *Server {
	s := newRuntime(cfg)
	s.worker = &Worker{Server: s}
	s.gateway = &Gateway{root: s, workers: []*Worker{s.worker}}
	s.gateway.snapshots.stop = make(chan struct{})
	s.gateway.attach(nil)
	return s
}

func normalizeStateUpdateLane(lane StateUpdateLane) StateUpdateLane {
	if lane == "" {
		return StateUpdateLaneDatagram
	}
	return lane
}

// normalizeServerTransport applies the Server-level transport default.
func normalizeServerTransport(transport golemnet.Transport) golemnet.Transport {
	if transport == "" {
		return golemnet.TransportWebTransport
	}
	return transport
}

func validateStateUpdateLane(cfg ServerConfig) {
	switch cfg.StateUpdateLane {
	case StateUpdateLaneStream:
		return
	case StateUpdateLaneDatagram:
		if cfg.Transport != golemnet.TransportWebTransport {
			panic(fmt.Sprintf("golem: StateUpdateLane %s requires TransportWebTransport", cfg.StateUpdateLane))
		}
	default:
		panic(fmt.Sprintf("golem: unknown StateUpdateLane %q", cfg.StateUpdateLane))
	}
}

// nextID atomically increments the entity ID counter and returns the new value.
// IDs start at 1; 0 is reserved as the sentinel for "not yet assigned".
func (s *Server) nextID() int64 {
	if s.Partitioned() {
		s = s.gateway.root
	}
	return atomic.AddInt64(&s.idCounter, 1)
}

// ReserveEntityID increments the counter and returns the reserved ID.
// Pass the returned value as the optional trailing argument to the generated
// NewSynced* constructor when you need to know the ID before the entity is
// registered (e.g. to wire up relationships between entities up-front).
func (s *Server) ReserveEntityID() int64 {
	return s.nextID()
}

// SetEntityIDCounter seeds the ID counter to n. The next auto-assigned or
// reserved ID will be n+1. Call this during server initialisation when
// loading persisted state so that new entities never collide with existing ones.
func (s *Server) SetEntityIDCounter(n int64) {
	if s.Partitioned() {
		s = s.gateway.root
	}
	atomic.StoreInt64(&s.idCounter, n)
}

// ServerBinder is implemented by entities that store a back-reference to the
// owning Server. CreateEntity calls BindServer after ID assignment and before
// registry Add/AddOwned so OnSpawn can use the bound server.
type ServerBinder interface {
	BindServer(*Server)
}

// CreateEntity registers e for simulation and replication. If the entity was
// constructed without an ID (EntityID() == 0), the next counter value is
// assigned automatically via EntityIDSetter. If e implements ServerBinder,
// BindServer is invoked after validation/ID assignment and before registry
// insertion so OnSpawn can call Server().
//
// When e implements ColliderProvider or ColliderProvider3D, its shape is
// registered on the configured named-layer helper after successful registry
// insertion and before OnSpawn. Registration is skipped without panicking when
// no layer helper is set — call SetCollisionLayers / SetCollisionLayers3D
// (or generated EnableCollision / EnableCollision3D) before spawning or
// snapshot-loading collidable entities. Failed duplicate insertion does not
// register a collider. Like a helper with no bound backend (Layers.Add panics),
// a helper rebound with Bind to a backend other than its space's own collision
// backend, or to another space's backend, panics after registry insertion and
// before any shape is registered or OnSpawn runs.
//
// With no extra owner arguments the entity is unowned (e.g. world NPC); with
// one argument that value is the owning session ID for command authority.
// More than one owner argument is invalid. The entity is placed in space 0;
// use CreateEntityIn to place it in another space.
func (s *Server) CreateEntity(e Entity, owner ...int64) error {
	return s.CreateEntityIn(0, e, owner...)
}

// CreateEntityIn is CreateEntity with the entity placed in space. EntitySpace
// reports the space as soon as the entity is registered, including in OnSpawn.
func (s *Server) CreateEntityIn(space SpaceID, e Entity, owner ...int64) error {
	if s.Partitioned() {
		return s.CreateEntityWithSetupIn(space, e, nil, owner...)
	}
	if len(owner) > 1 {
		return fmt.Errorf("golem: CreateEntity expects 0 or 1 owner session ID, got %d", len(owner))
	}

	if e.EntityID() == 0 {
		setter, ok := e.(registry.EntityIDSetter)
		if !ok {
			return fmt.Errorf("golem: entity has no ID and does not implement EntityIDSetter")
		}
		setter.SetEntityID(s.nextID())
	}

	if binder, ok := e.(ServerBinder); ok {
		binder.BindServer(s)
	}

	var err error
	if len(owner) == 1 {
		err = s.reg.AddOwnedWithoutSpawnIn(space, e, owner[0])
	} else {
		err = s.reg.AddWithoutSpawnIn(space, e)
	}
	if err != nil {
		return err
	}

	// After successful insertion, before OnSpawn, so spawn hooks observe the shape.
	s.registerCollider(e)
	registry.NotifySpawn(e)
	return nil
}

// DeleteEntity unregisters an entity by ID and queues a removal for clients.
// If the entity is a session avatar, both avatar indexes are cleared in O(1)
// before registry deletion. When the entity implements ColliderProvider or
// ColliderProvider3D and a matching layer helper is configured, its shape is
// removed after avatar index cleanup and before registry deletion (and thus
// before OnRemove). Safe to call repeatedly; does not hold the avatar mutex
// while invoking registry hooks (OnRemove) or interest operations.
// Physics attachments are destroyed before OnRemove. During accepted physics
// callbacks of the entity's space deletion is deferred to the next tick's input
// boundary. Inside SpaceTransfer.RebuildPhysics, which must not call Server
// APIs, deletion is deferred until MoveToSpace has finished (on the same tick),
// so the transfer stays atomic. During Worker handoff notifications a member
// is removed on the destination after all arrival hooks have finished.
// Partitioned audiences remain available to OnRemove until it returns or
// another entity claims the ID, whichever comes first.
func (s *Server) DeleteEntity(id int64) {
	s.requireLocal()
	var lifetime uint64
	if s.Partitioned() {
		a := s.gateway.authority(id)
		if a.transit != nil && a.transit.lane.source == s.worker.id {
			s.worker.cancelMember(id, a)
			return
		}
		if a.worker != s.worker {
			return
		}
		if tx := s.worker.notifying; tx != nil && tx.exclude[id] {
			tx.deletions = append(tx.deletions, memberIdentity{id: id, lifetime: a.lifetime})
			return
		}
		lifetime = a.lifetime
	}
	if s.transferring {
		s.transferDeletes = append(s.transferDeletes, id)
		return
	}
	rt := s.runtimeOf(id)
	ps, n := rt.phys(), rt.nav()
	if ps != nil && ps.dispatching {
		if err := ps.queueDelete(id); err != nil {
			ps.fault = err
		}
		return
	}
	if n != nil {
		if n.deleting[id] {
			return
		}
		n.deleting[id] = true
		defer delete(n.deleting, id)
	}
	s.clearAvatarByEntity(id)
	if err := ps.detachEntity(id); err != nil {
		ps.fault = err
		return
	}
	n.detach(id)
	if e, ok := s.reg.Get(id); ok {
		s.unregisterCollider(e)
		// Record the old assignment before OnRemove can reuse the ID.
		s.interestMu.Lock()
		if s.visibility.EntityGroup(id) != "" {
			if s.retiredGroups == nil {
				s.retiredGroups = make(map[int64]struct{})
			}
			s.retiredGroups[id] = struct{}{}
		}
		s.interestMu.Unlock()
	}
	if s.Partitioned() {
		defer s.gateway.audiences.retire(id, lifetime)
		s.worker.forget(id)
	} else if s.worker != nil && s.worker.paths != nil {
		delete(s.worker.paths, id)
	}
	if s.worker != nil && s.worker.groups != nil {
		s.worker.removeGroupMember(id)
	}
	s.reg.DeleteEntity(id)
	ps.clearPendingDelete(id)
}

// Get returns the entity with the given ID, or (nil, false) if not found.
func (s *Server) Get(id int64) (Entity, bool) {
	s.requireLocal()
	e, ok := s.reg.Get(id)
	if _, remote := e.(*replica); remote || ok && s.Partitioned() && s.gateway.authority(id).moving() {
		return nil, false
	}
	return e, ok
}

// Owner returns the session ID that owns the entity, if any.
func (s *Server) Owner(entityID int64) (sessionID int64, owned bool) {
	s.requireLocal()

	return s.reg.Owner(entityID)
}

// SetOwner updates the owning session of an existing entity for command
// authority immediately (e.g. reconnect with a new session ID). sessionID 0
// clears ownership. Ownership transfer does not transfer avatar identity:
// session↔avatar indexes from SpawnAvatar are unchanged. Re-bind avatars
// explicitly with SpawnAvatar after disconnect cleanup (or after DeleteEntity)
// rather than via SetOwner. In partitioned games, a change also invalidates
// queued player commands, even if the same session later regains ownership.
//
// Concurrent SetOwner calls are serialized under interestMu (lock order:
// interestMu before the registry mutex). Owner lookup, registry mutation, and
// ownership-refresh coalescing are atomic relative to other Server.SetOwner
// calls so a stale pre-change owner cannot be recorded. Locks are not held
// across network sends or registry hooks.
//
// For entities with visibility: owner vars, SetOwner also queues a replication
// confidentiality refresh processed on the next replication pass: the original
// old owner that still knows the entity receives public full state (clearing
// retained private fields), and the final new owner that knows it receives
// authoritative full state. Same-tick A→…→A coalesces to a no-op. Visibility:
// owner is replication redaction only — command authorization remains the
// separate Owner check used by generated routers.
//
// When the owner changes, entities implementing registry.StateRevisionBumper
// (generated entities do) advance their state revision without marking any
// field dirty, so the refresh or space-transition full state carries a newer
// revision than a late datagram record serialized for the previous owner view,
// which clients then discard as stale.
//
// The registry owner changes before the revision is bumped, and replication
// depends on that order: it chooses each recipient's view and serializes
// later, then re-checks ownership after producing owner-view bytes and sends
// the public view instead when the recipient lost the entity meanwhile. Bytes
// stamped with the bumped revision therefore always fail that re-check, while
// bytes serialized before the bump are older than the refresh. Keep the order.
func (s *Server) SetOwner(entityID, sessionID int64) bool {
	s.requireLocal()
	s.interestMu.Lock()
	defer s.interestMu.Unlock()

	return s.setOwnerLocked(entityID, sessionID)
}

func (s *Server) setOwnerLocked(entityID, sessionID int64) bool {
	var control *playerControl
	if s.Partitioned() {
		a := s.gateway.authority(entityID)
		if a.worker != s.worker {
			return false
		}
		control = a.control
	}
	e, exists := s.reg.Get(entityID)
	if !exists {
		return false
	}
	oldOwner, owned := s.reg.Owner(entityID)
	if !owned {
		oldOwner = 0
	}
	if oldOwner == sessionID {
		return true
	}
	// Owner first, revision second: replication's post-serialization
	// ownership re-check relies on this order.
	if !s.reg.SetOwner(entityID, sessionID) {
		return false
	}
	if control != nil {
		if _, published := s.reg.PublishedSpace(entityID); published {
			control.set(sessionID)
		}
	}
	if bumper, ok := e.(registry.StateRevisionBumper); ok {
		bumper.BumpStateRevision()
	}
	if entityIsOwnerScoped(e) {
		s.queueOwnershipRefreshLocked(entityID, oldOwner, sessionID)
	}
	return true
}

// All returns a snapshot of every registered entity.
func (s *Server) All() []Entity {
	s.requireLocal()
	all := s.reg.All()
	if s.Partitioned() {
		all = slices.DeleteFunc(all, func(e Entity) bool { _, remote := e.(*replica); return remote })
	}
	return all
}

// OwnedEntity verifies that entityID is owned by expectedOwner and returns the
// entity under a single registry read lock.
func (s *Server) OwnedEntity(entityID, expectedOwner int64) (Entity, bool) {
	s.requireLocal()
	e, ok := s.reg.OwnedEntity(entityID, expectedOwner)
	if _, remote := e.(*replica); remote || ok && s.Partitioned() && !s.gateway.authority(entityID).ownedBy(s.worker) {
		return nil, false
	}
	return e, ok
}

// Len returns the number of registered entities.
func (s *Server) Len() int {
	s.requireLocal()
	if s.Partitioned() {
		return len(s.All())
	}
	return s.reg.Len()
}

// SnapshotAll returns a full-state serialized update for every live entity.
func (s *Server) SnapshotAll() ([][]byte, error) {
	if s.Partitioned() {
		return nil, ErrPartitioned
	}
	return s.reg.SnapshotAll()
}

// OnTick registers the game logic callback invoked once per tick.
func (s *Server) OnTick(fn TickFunc) {
	s.requireLocal()

	s.onTick = fn
}

// OnTickStart appends a callback called at the very start of each tick,
// before entity updates and game logic. tick is the 1-based tick counter.
// Runs on the tick goroutine, so runtime/trace regions and pprof.Do labels
// nest cleanly with work done in OnTick and OnTickEnd.
func (s *Server) OnTickStart(fn func(tick uint64)) {
	s.requireLocal()

	s.onTickStart = append(s.onTickStart, fn)
}

// OnTickEnd appends a callback called at the end of each tick, after all
// entity updates and the broadcast flush. wall is the total tick wall time.
// Use it to record per-tick latency histograms or close trace regions opened
// in OnTickStart.
func (s *Server) OnTickEnd(fn func(tick uint64, wall time.Duration)) {
	s.requireLocal()

	s.onTickEnd = append(s.onTickEnd, fn)
}

// Tick returns the local simulation tick counter. The counter is 1-based and is
// incremented at the start of each tick before OnTickStart fires.
// Safe to read from OnTick, OnTickStart, and OnTickEnd. Use WireTick for
// client-facing timestamps shared across Workers.
func (s *Server) Tick() uint64 {
	s.requireLocal()
	return s.tick
}

// TickStats is a point-in-time view of the tick loop's timing, returned by
// Server.TickStats.
type TickStats struct {
	// Tick is the last completed tick (0 before the first tick completes).
	Tick uint64
	// TickRate is the configured ticks per second.
	TickRate int
	// Budget is the time available per tick, one second divided by TickRate.
	Budget time.Duration
	// LastDuration is the wall time of the last completed tick, measured like
	// OnTickEnd's wall argument: from just before OnTickStart callbacks to just
	// before OnTickEnd callbacks.
	LastDuration time.Duration
	// MaxDuration is the longest tick among the most recent TickRate to
	// 2*TickRate completed ticks (about the last one to two seconds), so a
	// single slow tick stays visible for at least a second and then ages out.
	MaxDuration time.Duration
	// Overruns counts completed ticks whose duration exceeded Budget since the
	// server started.
	Overruns uint64
}

// tickStatsRecorder publishes per-tick timing for TickStats. The tick
// goroutine is the only writer: the window fields are tick-local and the
// atomics are what other goroutines read. A tick costs three atomic stores
// plus an add on overrun; there are no locks or allocations.
type tickStatsRecorder struct {
	tick     atomic.Uint64
	last     atomic.Int64 // time.Duration
	max      atomic.Int64 // time.Duration
	overruns atomic.Uint64

	windowMax     time.Duration // tick goroutine only
	prevWindowMax time.Duration // tick goroutine only
	windowTicks   int           // tick goroutine only
}

func (r *tickStatsRecorder) record(tick uint64, wall time.Duration, budget time.Duration, tickRate int) {
	if wall > r.windowMax {
		r.windowMax = wall
	}
	r.windowTicks++
	recent := max(r.windowMax, r.prevWindowMax)
	if r.windowTicks >= tickRate {
		r.prevWindowMax = r.windowMax
		r.windowMax = 0
		r.windowTicks = 0
	}
	if wall > budget {
		r.overruns.Add(1)
	}
	r.last.Store(int64(wall))
	r.max.Store(int64(recent))
	r.tick.Store(tick)
}

// TickStats returns the tick loop's latest timing. It is safe to call from any
// goroutine at any time, including before Run and after it returns, and costs
// a few atomic loads; the fields are read individually, so a concurrent tick
// may make them describe adjacent ticks. Partitioned parents report the
// minimum completed tick, maximum durations and summed overrun count.
// Unlike Tick, which is only safe on
// the tick goroutine, this is the off-thread path for monitoring endpoints.
func (s *Server) TickStats() TickStats {
	if s.Partitioned() && s.worker == nil {
		var combined TickStats
		for i, w := range s.gateway.workers {
			current := w.TickStats()
			if i == 0 {
				combined = current
				continue
			}
			combined.Tick = min(combined.Tick, current.Tick)
			combined.MaxDuration = max(combined.MaxDuration, current.MaxDuration)
			combined.LastDuration = max(combined.LastDuration, current.LastDuration)
			combined.Overruns += current.Overruns
		}
		return combined
	}
	rate := s.config.TickRate
	var budget time.Duration
	if rate > 0 {
		budget = time.Second / time.Duration(rate)
	}
	return TickStats{
		Tick:         s.tickStats.tick.Load(),
		TickRate:     rate,
		Budget:       budget,
		LastDuration: time.Duration(s.tickStats.last.Load()),
		MaxDuration:  time.Duration(s.tickStats.max.Load()),
		Overruns:     s.tickStats.overruns.Load(),
	}
}

// Transport returns the integrated transport kind the server was configured
// with after defaults were applied (TransportWebTransport when
// ServerConfig.Transport was empty). It is immutable after NewServer and safe
// to call from any goroutine.
func (s *Server) Transport() Transport { return s.config.Transport }

// WebTransportSocketStats returns cumulative UDP counters in socket bind order.
// Its length is the actual socket count. Counters remain available through
// listener shutdown and are nil while the integrated listener is inactive.
func (s *Server) WebTransportSocketStats() []quic.ServerSocketStats {
	return s.listener.WebTransportSocketStats()
}

// OnUpdates registers a callback that receives all serialized entity updates
// (spawns, deltas, and removals) after each tick. When integrated networking
// is active the server broadcasts automatically. Use OnUpdates for extra
// logic like logging or counting. Interest mode invokes the callback with the
// unique flush payloads before per-session FOI sends (does not replace sends).
// The callback may retain its batch across ticks. Replacing entries in the
// batch does not change delivery. Treat the payload bytes as read-only.
func (s *Server) OnUpdates(fn UpdateFunc) {
	s.requireLocal()

	s.onUpdates = fn
}

// SessionCount returns the number of currently connected realtime sessions.
func (s *Server) SessionCount() int {
	if s == nil || s.listener == nil {
		return 0
	}
	return len(s.sessionIDs())
}

// ReplicationStats returns the latest completed replication counts. It is
// safe to call from any goroutine. A partitioned parent sums independently
// sampled Worker passes and reports the lowest completed tick, including
// zero for a Worker that has yet to finish its first pass.
func (s *Server) ReplicationStats() ReplicationStats {
	if s.Partitioned() && s.worker == nil {
		var total ReplicationStats
		for i, w := range s.gateway.workers {
			r := w.ReplicationStats()
			if i == 0 || r.LastTick < total.LastTick {
				total.LastTick = r.LastTick
			}
			total.DeltasFlushed += r.DeltasFlushed
			total.StreamBatchedFrames += r.StreamBatchedFrames
			total.StreamWireMsgs += r.StreamWireMsgs
			total.DatagramBatchedFrames += r.DatagramBatchedFrames
			total.DatagramWirePayloads += r.DatagramWirePayloads
		}
		return total
	}
	s.replStatsMu.Lock()
	defer s.replStatsMu.Unlock()
	return ReplicationStats{
		LastTick:              s.replLastTick,
		DeltasFlushed:         s.replDeltasFlushed,
		StreamBatchedFrames:   s.replStreamBatched,
		StreamWireMsgs:        s.replStreamMsgs,
		DatagramBatchedFrames: s.replDatagramBatched,
		DatagramWirePayloads:  s.replDatagramMsgs,
	}
}

// SetRemovalSerializer registers the function used to serialize EntityRemoved
// messages and clears any previous appender. Pass the generated synced.MarshalEntityRemoved.
func (s *Server) SetRemovalSerializer(fn RemovalSerializer) {
	s.requireLocal()

	s.removalSerializer = fn
	s.removalAppender = nil
}

// SetRemovalAppender registers a generated EntityRemoved serializer that can
// append directly to a stream batch. Passing nil clears the serializer.
func (s *Server) SetRemovalAppender(fn func([]byte, int64, uint64) []byte) {
	s.requireLocal()

	if fn == nil {
		s.SetRemovalSerializer(nil)
		return
	}
	s.removalAppender = fn
	s.removalSerializer = func(id int64, rev uint64) ([]byte, error) { return fn(nil, id, rev), nil }
}

// SetCollisionBackend attaches space 0's collision backend to the server. When
// set, each tick syncs space-0 entity positions into the backend, steps it,
// reads physics corrections back via PositionWriter, and fires OnContact
// handlers. Space(id).SetCollisionBackend configures other spaces.
// Shape registration (Add/Remove) remains in game code. MoveToSpace moves only
// schema colliders (ColliderProvider) registered through the layer helper;
// move shapes the game registers on a backend itself in
// SpaceTransfer.MoveShapes, which finds both spaces' backends through
// CollisionBackend and Space.CollisionBackend.
// Call before Run or on the tick goroutine (not enforced). Panics when b
// already serves another space, as its backend or bound to its layer helper:
// each space needs its own backend. A typed nil (such as a nil backend
// pointer) is treated as nil. For partitioned games, Run rejects backends
// without capture and placement support. Installing one during Run panics.
func (s *Server) SetCollisionBackend(b collision.Backend) {
	s.requireLocal()

	if nilService(b) {
		b = nil
	}
	s.mustBackendUnshared("SetCollisionBackend", "collision backend", 0, b, collisionOf, layersBackendOf)
	s.space0.collision = b
}

// SetCollision3DBackend attaches space 0's 3D collision backend to the server.
// When set, each tick syncs space-0 3D entity positions into the backend, steps
// it, reads corrections back via Position3DWriter, and fires OnContact3D
// handlers. Space(id).SetCollision3DBackend configures other spaces. As with
// SetCollisionBackend, shapes the game registers itself move only through
// SpaceTransfer.MoveShapes. Panics when b already serves another space, as its
// backend or bound to its layer helper. A typed nil is treated as nil.
// Partitioned games require shape capture, placement checks and
// CaptureRetirement(id int64) func(). Cleanup must remove only the captured
// registration. Add and Set replace it, while Update preserves it. Run rejects
// incompatible backends and installing one during Run panics.
func (s *Server) SetCollision3DBackend(b collision3d.Backend) {
	s.requireLocal()

	if nilService(b) {
		b = nil
	}
	s.mustBackendUnshared("SetCollision3DBackend", "3D collision backend", 0, b, collision3DOf, layers3DBackendOf)
	s.space0.collision3D = b
}

// CollisionBackend returns space 0's 2D collision backend, or nil. It is
// read-only access for game code that registers its own shapes, such as a
// SpaceTransfer.MoveShapes hook. Call on the tick goroutine or before Run.
func (s *Server) CollisionBackend() collision.Backend {
	return s.space0.collision
}

// CollisionBackend3D returns space 0's 3D collision backend, or nil, like
// CollisionBackend.
func (s *Server) CollisionBackend3D() collision3d.Backend {
	return s.space0.collision3D
}

// OnContact registers a callback invoked after each collision step when at
// least one contact was detected. Contacts include both solid overlaps and
// trigger overlaps (Depth == 0 for triggers). MoveToSpace and SetEntitySpace
// return an error wrapping physics3d.ErrBusy during the collision phase,
// including this callback and per-entity contact events; move entities with
// Server.Post instead.
func (s *Server) OnContact(fn ContactFunc) {
	s.requireLocal()

	s.onContact = fn
}

// OnContact3D registers a callback invoked after each 3D collision step when at
// least one contact was detected. Like OnContact, it cannot move entities
// between spaces directly; use Server.Post.
func (s *Server) OnContact3D(fn Contact3DFunc) {
	s.requireLocal()

	s.onContact3D = fn
}

// Handler returns the configured transport endpoint handler for external
// mounting on a custom router. When using WebTransport, pair it with
// WebTransportServer on a caller-owned HTTP/3 server.
func (s *Server) Handler() http.HandlerFunc {
	return s.listener.Handler()
}

// WebSocketHandler returns a WebSocket endpoint handler backed by the same
// sessions, hooks, snapshots, and game loop as the configured primary
// transport. Mount it on a caller-owned HTTP server to provide a fallback for
// a WebTransport primary endpoint.
func (s *Server) WebSocketHandler() http.HandlerFunc {
	return s.listener.WebSocketHandler()
}

// WebTransportServer returns the configured WebTransport server for callers
// that mount Server.Handler on a caller-owned HTTP/3 server from
// github.com/demiurgos-hub/quic-go/http3. Callers own TLS configuration
// and server startup. For a custom QUIC accept loop,
// see [golemnet.Listener.WebTransportServer] for the required QUIC settings.
func (s *Server) WebTransportServer(h3 *http3.Server) *webtransport.Server {
	return s.listener.WebTransportServer(h3)
}

// MapFileHandler returns an http.Handler that serves map files from dir.
// Mount it on a custom router when using an external HTTP server:
//
//	mux.Handle("/maps/", http.StripPrefix("/maps/", server.MapFileHandler("maps/")))
//
// When using the integrated server, set ServerConfig.MapDir instead.
func (s *Server) MapFileHandler(dir string) http.Handler {
	return http.FileServer(http.Dir(dir))
}

// OnUpgrade registers a hook called before transport session acceptance. The
// hook receives the HTTP request for auth inspection; returning a non-nil
// error rejects the request with HTTP 401. The returned value is stored in
// Session.Data before OnConnect fires. It runs on the request's goroutine.
//
// An accepted upgrade can still fail before it becomes a session. Every
// upgrade for which the hook returns a nil error ends in exactly one of
// OnConnect (followed later by OnDisconnect while the server runs) or
// OnUpgradeAbandoned, so state the hook acquired, such as a character loaded
// for the player, can always be released. Call it before Run.
func (s *Server) OnUpgrade(fn func(*http.Request) (any, error)) {
	if s.Partitioned() {
		s = s.gateway.root
	}
	s.upgradeHooked = fn != nil
	s.listener.OnUpgrade(fn)
}

// OnUpgradeAbandoned registers a hook for upgrades OnUpgrade accepted that
// the game never saw as a session: the WebSocket accept, WebTransport
// upgrade or stream accept failed, the client dropped the connection, the
// initial snapshot could not be sent, or the server shut down first. It
// receives the data OnUpgrade returned, and runs once per such upgrade, never
// for one that reached OnConnect.
//
// While the server runs it fires on the tick goroutine, ordered with the
// other session events, so it may touch game state and call SubmitTask or
// Server methods directly. Upgrades abandoned during shutdown, including
// sessions whose OnConnect the stopped loop never delivered, are reported
// after the tick loop and every connection handler have finished, on the
// goroutine that ran the loop, before Run returns: game state is still safe
// to touch, but SubmitTask and Post are already rejected, so release the
// state synchronously there (Running reports false). Shutdown can also begin
// right after a check of Running, so a callback that hands the release to
// SubmitTask or Post must handle their refusal: keep the release pending
// until it is done and run it synchronously when a submission is refused.
// Sessions that did reach OnConnect get no OnDisconnect at shutdown, as
// before. Call it before Run.
func (s *Server) OnUpgradeAbandoned(fn func(data any)) {
	if s.Partitioned() {
		s = s.gateway.root
	}
	s.onUpgradeAbandoned = fn
}

// SetWebTransportCheckOrigin overrides the WebTransport origin policy.
// Rejected requests receive HTTP 403 before OnUpgrade runs. Passing nil
// restores the policy built from ServerConfig.
func (s *Server) SetWebTransportCheckOrigin(fn func(*http.Request) bool) {
	s.listener.SetWebTransportCheckOrigin(fn)
}

// SetWebSocketCheckOrigin overrides the WebSocket origin policy used by
// Handler and WebSocketHandler (and the integrated WebSocket listener).
// Rejected requests receive HTTP 403 before the upgrade and before OnUpgrade.
// Passing nil restores the policy built from ServerConfig, which accepts
// requests without an Origin header, same-origin requests, origins listed in
// WebTransportAllowedOrigins, same-hostname origins when
// WebTransportAllowSameHostOrigin is set, and loopback-to-loopback requests.
// Install a function that always returns true to accept any origin. Call it
// before Run.
func (s *Server) SetWebSocketCheckOrigin(fn func(*http.Request) bool) {
	s.listener.SetWebSocketCheckOrigin(fn)
}

// OnConnect registers a hook called when a client connects and receives the
// world-state snapshot. The hook fires on the tick goroutine, so it is safe
// to call CreateEntity and other Server methods directly.
func (s *Server) OnConnect(fn func(*Session)) {
	s.requireLocal()

	s.onConnect = fn
}

// OnMessage registers a hook called when a client sends a binary message.
// The hook fires on the tick goroutine, so it is safe to call CreateEntity,
// DeleteEntity, and other Server methods directly.
func (s *Server) OnMessage(fn func(*Session, []byte)) {
	s.requireLocal()

	s.onMessage = fn
}

// OnDatagram registers a hook called when a client sends an unreliable datagram.
// The hook fires on the tick goroutine, so it is safe to call Server methods directly.
func (s *Server) OnDatagram(fn func(*Session, []byte)) {
	s.requireLocal()

	s.onDatagram = fn
}

// OnReliableUnordered registers a hook called when a client sends a reliable unordered datagram.
// The hook fires on the tick goroutine, so it is safe to call Server methods directly.
func (s *Server) OnReliableUnordered(fn func(*Session, []byte)) {
	s.requireLocal()

	s.onReliableUnordered = fn
}

// OnReliableOrdered registers a hook called when a client sends a reliable ordered datagram.
// The hook fires on the tick goroutine, so it is safe to call Server methods directly.
func (s *Server) OnReliableOrdered(fn func(*Session, []byte)) {
	s.requireLocal()

	s.onReliableOrdered = fn
}

// OnDisconnect registers a hook called when a client disconnects.
// The hook fires on the tick goroutine before automatic avatar cleanup, so
// Avatar / AvatarOf still resolve during the callback. After the hook returns,
// the server RemoveFOI (when interest is enabled), deletes any avatar still
// bound to the session (including a replacement spawned inside the callback),
// and clears avatar indexes — replacements are reaped so they cannot leak past
// disconnect. It is safe to call DeleteEntity and other Server methods from the
// hook. Disconnect events from the listener always carry a non-nil *Session.
func (s *Server) OnDisconnect(fn func(*Session)) {
	s.requireLocal()

	s.onDisconnect = fn
}

// Send delivers a single binary message to a specific session without
// altering bytes. When integrated networking uses the ServerMessage envelope,
// entity payloads must already be wrapped (e.g. WrapEntityUpdate); world
// payloads must use WrapWorldUpdate.
func (s *Server) Send(sessionID int64, data []byte) error {
	return s.listener.Send(sessionID, data)
}

// Broadcast sends a set of binary messages to every connected session.
// On a Worker it reaches only that Worker's sessions.
func (s *Server) Broadcast(data [][]byte) error {
	if s.Partitioned() && s.worker != nil {
		frames := make([][]byte, len(data))
		for i, raw := range data {
			frames[i] = s.listener.Wrap(raw)
		}
		for _, id := range s.sessionIDs() {
			if err := s.listener.SendBatch(id, frames); err != nil && !isDisconnectedSessionSend(err) {
				return err
			}
		}
		return nil
	}
	return s.listener.Broadcast(data)
}

// BroadcastEvent sends a pre-wrapped server event frame to every connected
// session without applying the entity messageWrapper. On a Worker it
// reaches only that Worker's sessions.
func (s *Server) BroadcastEvent(data []byte) error {
	if s.Partitioned() && s.worker != nil {
		return s.listener.SendRawTo(s.sessionIDs(), data)
	}
	return s.listener.BroadcastRaw(data)
}

// SendServerEvent sends one marshalled ServerEvent to a session on the chosen
// delivery lane. Sessions without that datagram lane, such as WebSocket
// clients, receive it on the reliable stream. Generated event senders call
// this for every delivery. An event sent to a session whose space changes on
// this tick, before the replication pass that announces the change, is held
// and sent on the stream right after the transition (space_events.go), and
// datagram-lane events then use the stream until the client acknowledges it.
//
// A datagram-lane event sent before the tick of a space change can still be
// in flight when the client switches; the client then drops it, also on the
// reliable lanes (see EventDelivery). Use EventStream for events that must
// arrive whatever space the session is in.
//
// During a Worker tick, a stream event for a local session is queued in
// order immediately. Its writer may wake at tick end with the state batch.
// Datagram acknowledgements and other Workers do not wait for this tick.
func (s *Server) SendServerEvent(sessionID int64, delivery EventDelivery, event []byte) error {
	if delivery == EventStream {
		if w := s.worker; w != nil && w.partition != nil {
			w.sessionMu.Lock()
			if w.collectEvents && w.localSessions[sessionID] != nil {
				defer w.sessionMu.Unlock()
				return w.eventWakes.SendStreamServerEvent(s.listener, sessionID, event)
			}
			w.sessionMu.Unlock()
		}
		return s.listener.SendStreamServerEvent(sessionID, event)
	}
	return s.listener.SendEvent(sessionID, delivery, event, WrapServerEvent(event))
}

// BroadcastServerEvent sends one marshalled ServerEvent to every connected
// session on the chosen delivery lane, with the same stream fallback and
// space-switch ordering as SendServerEvent. On a Worker it reaches only
// that Worker's sessions.
func (s *Server) BroadcastServerEvent(delivery EventDelivery, event []byte) error {
	if s.Partitioned() && s.worker != nil {
		return s.listener.SendEventTo(s.sessionIDs(), delivery, event, WrapServerEvent(event))
	}
	return s.listener.BroadcastEvent(delivery, event, WrapServerEvent(event))
}

// SendUnreliable sends one lossy datagram to a specific session when supported.
func (s *Server) SendUnreliable(sessionID int64, data []byte) error {
	return s.listener.SendUnreliable(sessionID, data)
}

// BroadcastUnreliable sends one lossy datagram to every datagram-capable
// session in this Server's or Worker's scope. A pure WebSocket server
// returns ErrUnreliableNotSupported.
func (s *Server) BroadcastUnreliable(data []byte) error {
	if s.Partitioned() && s.worker != nil {
		return s.listener.SendUnreliableTo(s.sessionIDs(), data)
	}
	return s.listener.BroadcastUnreliable(data)
}

// SendReliableUnordered sends one reliable unordered datagram to a specific session when supported.
func (s *Server) SendReliableUnordered(sessionID int64, data []byte) error {
	return s.listener.SendReliableUnordered(sessionID, data)
}

// BroadcastReliableUnordered sends one reliable unordered datagram to every
// datagram-capable session in this Server's or Worker's scope. A pure
// WebSocket server returns ErrReliableDatagramsNotSupported.
func (s *Server) BroadcastReliableUnordered(data []byte) error {
	if s.Partitioned() && s.worker != nil {
		return s.listener.SendReliableUnorderedTo(s.sessionIDs(), data)
	}
	return s.listener.BroadcastReliableUnordered(data)
}

// SendReliableOrdered sends one reliable ordered datagram to a specific session when supported.
func (s *Server) SendReliableOrdered(sessionID int64, data []byte) error {
	return s.listener.SendReliableOrdered(sessionID, data)
}

// BroadcastReliableOrdered sends one reliable ordered datagram to every
// datagram-capable session in this Server's or Worker's scope. A pure
// WebSocket server returns ErrReliableDatagramsNotSupported.
func (s *Server) BroadcastReliableOrdered(data []byte) error {
	if s.Partitioned() && s.worker != nil {
		return s.listener.SendReliableOrderedTo(s.sessionIDs(), data)
	}
	return s.listener.BroadcastReliableOrdered(data)
}

// WebTransportCertificateHashes returns the digests of the certificate the
// integrated WebTransport listener is currently serving, or nil before it is
// loaded. After ReloadTLSCertificate (or a TLSReloadInterval poll) succeeds it
// reports the new certificate, so RealtimeConfigHandler publishes it at once.
func (s *Server) WebTransportCertificateHashes() []golemnet.CertificateHash {
	return s.listener.CertificateHashes()
}

// ErrTLSCertificateReloadUnsupported reports that the server has no integrated
// WebTransport listener serving TLSCertFile/TLSKeyFile, so there is nothing to
// reload (no Addr, WebSocket transport, or DevSelfSignedCert).
var ErrTLSCertificateReloadUnsupported = golemnet.ErrTLSCertificateReloadUnsupported

// ErrTLSCertificateNotLoaded reports that the integrated WebTransport listener
// has not loaded its initial certificate yet; wait for WaitReady.
var ErrTLSCertificateNotLoaded = golemnet.ErrTLSCertificateNotLoaded

// ReloadTLSCertificate re-reads ServerConfig.TLSCertFile and TLSKeyFile,
// validates the pair, and atomically switches the integrated WebTransport
// listener to it. New handshakes get the new certificate and
// WebTransportCertificateHashes reports its hashes; existing sessions are
// unaffected. On error the previous certificate keeps serving.
//
// It returns an error wrapping ErrTLSCertificateReloadUnsupported when there is
// no integrated WebTransport listener with certificate files (Addr empty,
// WebSocket transport, DevSelfSignedCert, or a caller-owned HTTP/3 server), and
// ErrTLSCertificateNotLoaded before Run has loaded the initial certificate
// (wait for WaitReady). It is safe for concurrent use from any goroutine.
func (s *Server) ReloadTLSCertificate() error {
	if s.config.Addr == "" {
		return fmt.Errorf("golem: no integrated listener (ServerConfig.Addr is empty): %w", ErrTLSCertificateReloadUnsupported)
	}
	return s.listener.ReloadCertificate()
}

// WaitReady blocks until the integrated listener has prepared its transport
// endpoint. When WebTransport is active, the TLS certificate has been resolved
// after this returns nil.
func (s *Server) WaitReady(ctx context.Context) error {
	if s.config.Addr == "" {
		return nil
	}
	return s.listener.WaitReady(ctx)
}

// SessionsKnowing returns the sorted IDs of all sessions that currently have
// entityID in their actual replication known set. In interest mode this is the
// FOI known set; in broadcast mode it is the broadcast known set seeded by
// successful connect snapshots and updated by replication decisions. It never
// consults raw visibility-group membership — a session that just joined a
// group is not returned until the next replication pass queues full state.
// On a partitioned Server or any Worker the audience spans all Workers.
// Handoffs preserve the previous decision until the destination commits its
// first diff. OnRemove can still address that audience until it returns
// or the ID is claimed for a new lifetime.
// The returned slice belongs to the caller. Safe to call concurrently.
func (s *Server) SessionsKnowing(entityID int64) []int64 {
	if s.interest != nil {
		var result []int64
		if s.Partitioned() {
			result = s.gateway.audiences.sessions(entityID)
		} else {
			if !s.interest.MayHaveSlot(entityID) {
				return nil
			}
			s.interestMu.Lock()
			result = s.interest.AppendSessionsKnowing(nil, entityID)
			s.interestMu.Unlock()
		}
		if len(result) == 0 {
			return nil
		}
		result = s.listener.FilterConnectedSessions(result)
		if len(result) == 0 {
			return nil
		}
		slices.Sort(result)
		return result
	}
	allSessions := s.sessionIDs()
	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	var result []int64
	for _, sid := range allSessions {
		if s.sessionKnowsEntityLocked(sid, entityID) {
			result = append(result, sid)
		}
	}
	return result
}

// JoinVisibilityGroup adds sessionID to the named visibility group.
// Grouped entities assigned to that group replicate only to members.
// Concurrency-safe under interestMu and never waits on network I/O.
// Policy is point-in-time: a join after a replication/snapshot decision takes
// effect on the next pass (via known-set enter/stay), and does not revoke
// frames already selected or queued.
func (s *Server) JoinVisibilityGroup(sessionID int64, group string) {
	s.requireLocal()

	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	s.visibility.JoinGroup(sessionID, group)
}

// LeaveVisibilityGroup removes sessionID from the named visibility group.
// Concurrency-safe under interestMu and never waits on network I/O.
// A leave after a replication/snapshot decision takes effect on the next pass
// (known recipients get EntityRemoved when no longer allowed).
func (s *Server) LeaveVisibilityGroup(sessionID int64, group string) {
	s.requireLocal()

	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	s.visibility.LeaveGroup(sessionID, group)
}

// SetEntityVisibilityGroup assigns entityID to group. An empty group clears the
// assignment and makes the entity public (replicated to all otherwise-eligible
// sessions). Concurrency-safe under interestMu and never waits on network I/O.
// Public→grouped (and other) mutations after a blind/filtered decision or
// connect-snapshot ID selection apply on the next replication pass via
// known-set removal/full transitions; already selected/queued frames are not
// retroactively revoked. Assign a replacement's group after reusing an ID,
// even if the group name is unchanged.
func (s *Server) SetEntityVisibilityGroup(entityID int64, group string) {
	s.requireLocal()

	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	delete(s.retiredGroups, entityID)
	s.visibility.SetEntityGroup(entityID, group)
}

// AssignFOI associates a session with a circular field of interest centred
// on the given entity. When the session's previous FOI was removed with
// RemoveFOI, the next replication pass removes from the client every entity it
// still holds from that FOI that the new field of interest does not cover;
// those it covers get a full state. Panics if interest management is not
// enabled (CellSize <= 0).
// Concurrency-safe with other Server FOI APIs via interestMu.
func (s *Server) AssignFOI(sessionID, entityID int64, radius, margin float64) {
	if err := s.checkFOI(radius, margin); err != nil {
		panic(err)
	}
	if s.interest == nil {
		panic("golem: AssignFOI called but interest management is not enabled (CellSize <= 0)")
	}
	s.interestMu.Lock()
	// Entities orphaned by an earlier RemoveFOI stay in foiOrphanKnown: the
	// next replication pass exits those the new field of interest does not
	// cover (takeFOIOrphansLocked).
	hadFOI := s.interest.HasFOI(sessionID)
	s.interest.AssignFOI(sessionID, entityID, radius, margin)
	if !hadFOI {
		// Kept while the anchor is missing; replaced once it resolves.
		s.interest.SetSessionSpace(sessionID, s.fallbackSessionSpaceLocked(sessionID))
	}
	pending := s.switchPendingLocked(sessionID)
	s.interestMu.Unlock()
	if pending {
		s.holdSessionEvents(sessionID)
	}
}

// RemoveFOI removes a session's field of interest and clears its known set.
// The client keeps the entities it knew, frozen, until a later space
// transition of the session (for example after SetSessionSpace) removes them,
// or until the first replication pass after AssignFOI removes those outside
// the new field of interest.
// Panics if interest management is not enabled.
// Concurrency-safe with other Server FOI APIs via interestMu.
func (s *Server) RemoveFOI(sessionID int64) {
	s.requireLocal()

	s.removeFOI(sessionID, true)
}

// removeFOI removes a session's FOI. With keepOrphans, the entities the session
// knew are remembered so its next space transition removes them; disconnect
// and avatar rollback paths skip that.
func (s *Server) removeFOI(sessionID int64, keepOrphans bool) {
	if s.interest == nil {
		panic("golem: RemoveFOI called but interest management is not enabled (CellSize <= 0)")
	}
	s.interestMu.Lock()
	known := s.detachViewLocked(sessionID)
	pending := s.switchPendingLocked(sessionID)
	if keepOrphans && len(known) > 0 {
		s.keepFOIOrphansLocked(sessionID, known)
	}
	s.interestMu.Unlock()
	if pending {
		s.holdSessionEvents(sessionID)
	}
}

// Caller holds interestMu. Each caller chooses when the client should
// forget the detached view and whether to hold events for a space change.
func (s *Server) detachViewLocked(sessionID int64) map[int64]struct{} {
	known := s.interest.RemoveFOI(sessionID)
	if s.Partitioned() {
		previous := s.worker.restoreKnown[sessionID]
		delete(s.worker.restoreKnown, sessionID)
		s.worker.removeAudience(sessionID, known, previous)
	}
	return known
}

// keepFOIOrphansLocked remembers the entities a session knew when its FOI was
// removed. Caller holds interestMu.
func (s *Server) keepFOIOrphansLocked(sessionID int64, known map[int64]struct{}) {
	// Zero means the deletion has yet to be recorded or resolved at exit.
	orphans := s.foiOrphanKnown[sessionID]
	if orphans == nil {
		orphans = make(map[int64]uint64, len(known))
		s.foiOrphanKnown[sessionID] = orphans
	}
	for id := range known {
		if _, recorded := orphans[id]; !recorded {
			orphans[id] = 0
		}
	}
}

// takeFOIOrphansLocked hands the RemoveFOI orphans of every session that has
// an FOI again (a diff this pass) to that diff: each orphan the diff does not
// enter, keep or exit is added to Exited, so the client drops what it kept
// from the removed FOI. The returned map holds each such session's orphan
// revisions for wrappedExitWithFallback; the sessions' orphan sets are
// dropped. Sessions without an FOI keep theirs. Caller holds interestMu.
func (s *Server) takeFOIOrphansLocked(diffs map[int64]*interest.Diff) map[int64]map[int64]uint64 {
	if len(s.foiOrphanKnown) == 0 {
		return nil
	}
	var taken map[int64]map[int64]uint64
	for sid, orphans := range s.foiOrphanKnown {
		diff := diffs[sid]
		if diff == nil {
			continue
		}
		listed := make(map[int64]struct{}, len(diff.Entered)+len(diff.Stayed)+len(diff.Exited))
		for _, ids := range [][]int64{diff.Entered, diff.Stayed, diff.Exited} {
			for _, id := range ids {
				listed[id] = struct{}{}
			}
		}
		start := len(diff.Exited)
		for id := range orphans {
			if _, ok := listed[id]; !ok {
				diff.Exited = append(diff.Exited, id)
			}
		}
		slices.Sort(diff.Exited[start:])
		if taken == nil {
			taken = make(map[int64]map[int64]uint64)
		}
		taken[sid] = orphans
		delete(s.foiOrphanKnown, sid)
	}
	return taken
}

// recordOrphanRemovals stores the removal revisions of entities deleted this
// tick that sessions still hold as RemoveFOI orphans, so their later exits are
// not discarded by clients as stale. Tick goroutine only.
func (s *Server) recordOrphanRemovals(result *registry.FlushResult) {
	if len(result.Removals) == 0 {
		return
	}
	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	for _, orphans := range s.foiOrphanKnown {
		for i, id := range result.Removals {
			if rev, ok := orphans[id]; ok && rev == 0 {
				orphans[id] = result.RemovalRevisions[i]
			}
		}
	}
}

// hasFOI reports whether sessionID currently has an assigned FOI.
// Returns false when interest management is disabled.
func (s *Server) hasFOI(sessionID int64) bool {
	if s.interest == nil {
		return false
	}
	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	return s.interest.HasFOI(sessionID)
}

// PushWorldData broadcasts the current value of a single world data type to
// all connected sessions. Returns nil if the name is not in the store or the
// broadcast succeeds. Returns a non-nil error if serialization fails.
// Reliable frames are capped at 256 KiB; oversized embedded maps should
// use map_url instead of tile_data.
//
// On a Worker only that Worker's sessions receive the push, including
// assigned sessions awaiting the Worker's OnConnect callback.
// Sessions whose announced space defines name in its own store
// (Space(id).World()) keep that space's value and are skipped; use
// Space(id).PushWorldData for them. Recipient selection and the enqueue are
// atomic with space transitions, so the push is ordered with them from any
// goroutine.
func (s *Server) PushWorldData(name string) error {
	d := s.World.Get(name)
	if d == nil {
		return nil
	}
	data, err := d.MarshalUpdate()
	if err != nil {
		return err
	}
	frame := WrapWorldUpdate(data)
	s.announceMu.RLock()
	defer s.announceMu.RUnlock()
	if overriding := s.spacesOverridingWorld(name); len(overriding) > 0 {
		recipients := s.sessionsOutsideSpaces(overriding)
		if s.testHookWorldPushSelected != nil {
			s.testHookWorldPushSelected()
		}
		return s.listener.SendRawTo(recipients, frame)
	}
	if s.Partitioned() && s.worker != nil {
		return s.listener.SendRawTo(s.worker.assignedSessionIDs(true), frame)
	}
	return s.listener.BroadcastRaw(frame)
}

// SendWorldData serializes data directly, wraps it with WrapWorldUpdate, and
// sends it on the reliable stream to one session. It does not read or mutate
// Server.World, so two sessions can receive different generated values that
// share the same WorldName. Nil and typed-nil data return an error. Marshal
// failures, oversize reliable frames (256 KiB cap), and disconnected
// sessions propagate. Prefer map_url when payloads may exceed the frame cap.
// Names listed in WorldSnapshotExclude are omitted from connect snapshots;
// callers own delivering those values (for example via this method).
func (s *Server) SendWorldData(sessionID int64, data WorldData) error {
	if isNilWorldData(data) {
		return errors.New("golem: SendWorldData requires non-nil world data")
	}
	payload, err := data.MarshalUpdate()
	if err != nil {
		return err
	}
	return s.Send(sessionID, WrapWorldUpdate(payload))
}

// SendStoredWorldData sends the currently stored world value for name to one
// session: the value in the store of the session's announced space
// (Space(id).World()) when that store defines name, otherwise the value in
// Server.World. Returns nil when the name is missing (same no-op as
// PushWorldData).
// Marshal failures, oversize reliable frames, and disconnected sessions
// propagate. Prefer SendWorldData when delivering a per-session value that
// must not replace Server.World. Resolving the value and the enqueue are
// atomic with space transitions, from any goroutine.
func (s *Server) SendStoredWorldData(sessionID int64, name string) error {
	for attempt := 1; ; attempt++ {
		// Serialize without announceMu (MarshalUpdate is game code), then make
		// sure under the lock that the session is still in the space the value
		// was resolved for and that no value changed.
		stamp := s.worldStamp()
		space := s.worldSpaceOf(sessionID)
		d := s.resolveWorld(space, name)
		var frame []byte
		if d != nil {
			payload, err := d.MarshalUpdate()
			if err != nil {
				return err
			}
			frame = WrapWorldUpdate(payload)
		}
		s.announceMu.RLock()
		if s.worldStamp() == stamp && s.worldSpaceOf(sessionID) == space {
			defer s.announceMu.RUnlock()
			if d == nil {
				return nil
			}
			return s.Send(sessionID, frame)
		}
		s.announceMu.RUnlock()
		if attempt == worldSerializeAttempts {
			return errWorldDataUnstable(fmt.Sprintf("session %d", sessionID))
		}
	}
}

// normalizeWorldSnapshotExclude copies names, dropping empties and duplicates
// so NewServer owns an immutable-after-construction exclusion list.
func normalizeWorldSnapshotExclude(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func worldSnapshotExcludeSet(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	return set
}

// isNilWorldData reports whether data is a nil interface or a typed nil
// (pointer/map/slice/chan/func/interface). Non-nillable concrete values are
// never treated as nil.
func isNilWorldData(data WorldData) bool {
	if data == nil {
		return true
	}
	v := reflect.ValueOf(data)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// enqueue pushes m onto the message queue without blocking the connection
// goroutine. When the queue is full a message, datagram or feedback event is
// dropped with a warning; a connect, disconnect or abandoned upgrade waits in
// the overflow instead, so the game always learns that a session began or
// ended. Order is kept: once the overflow holds an event, later events follow
// it there until the next take.
//
// The overflow stays bounded: every lifecycle event belongs to a request
// that holds a session reservation (admitSession), at most two each.
func (s *Server) enqueue(m pendingMsg) {
	s.msgMu.Lock()
	if len(s.msgOverflow) == 0 {
		select {
		case s.msgQueue <- m:
			s.msgMu.Unlock()
			return
		default:
		}
	}
	if m.kind.lifecycle() {
		s.msgOverflow = append(s.msgOverflow, m)
		s.msgMu.Unlock()
		return
	}
	s.msgMu.Unlock()
	// Logged outside the lock, so slow log output cannot hold up the tick.
	sessID := int64(0)
	if m.sess != nil {
		sessID = m.sess.ID
	}
	log.Printf("golem: msgQueue full, dropping %d event for session %d", m.kind, sessID)
}

// admitSession is the listener's session admission: it reserves room for one
// request's lifecycle events, or refuses when maxSessionReservations are
// held. The reservation is released when the tick delivers the request's
// disconnect or abandoned upgrade, or by the listener when the request ends
// without either.
func (s *Server) admitSession() (func(), bool) {
	s.msgMu.Lock()
	defer s.msgMu.Unlock()
	limit := maxSessionReservations
	if s.Partitioned() {
		limit *= len(s.gateway.workers)
	}
	if s.sessionReservations >= limit {
		return nil, false
	}
	s.sessionReservations++
	return s.releaseSessionReservation, true
}

func (s *Server) releaseSessionReservation() {
	if s.Partitioned() {
		s = s.gateway.root
	}
	s.msgMu.Lock()
	if s.sessionReservations > 0 {
		s.sessionReservations--
	}
	s.msgMu.Unlock()
}

// takeSessionEvents returns every queued session event in arrival order: the
// channel's, then the overflow's. The slice is reused by the next call.
func (s *Server) takeSessionEvents() []pendingMsg {
	s.msgMu.Lock()
	defer s.msgMu.Unlock()
	batch := s.msgScratch[:0]
	for {
		select {
		case m := <-s.msgQueue:
			batch = append(batch, m)
			continue
		default:
		}
		break
	}
	batch = append(batch, s.msgOverflow...)
	clear(s.msgOverflow)
	s.msgOverflow = s.msgOverflow[:0]
	if cap(s.msgOverflow) > msgRetainCap {
		s.msgOverflow = nil
	}
	s.msgScratch = batch
	return batch
}

// doneWithBatch clears a batch takeSessionEvents returned and lets a scratch
// slice that grew past msgRetainCap go.
func (s *Server) doneWithBatch(batch []pendingMsg) {
	clear(batch)
	if cap(batch) > msgRetainCap {
		s.msgMu.Lock()
		s.msgScratch = nil
		s.msgMu.Unlock()
	}
}

// enqueueUpgradeAbandoned is installed on the Listener as the
// OnUpgradeAbandoned hook. It runs on the request goroutine.
func (s *Server) enqueueUpgradeAbandoned(data any) {
	s.enqueue(pendingMsg{kind: msgUpgradeAbandoned, upgradeData: data})
}

// finishSessionEvents reports the upgrades abandoned during shutdown. Run
// calls it after the tick loop has stopped and CloseSessions has waited for
// every connection handler, so no event can follow. Connects the loop never
// delivered become abandoned upgrades, and the events queued behind them for
// those sessions are skipped; the rest are dropped as before.
//
// It also runs when Run unwinds from a panic, including one in a session hook:
// the batch that hook was dispatched from continues here, so an abandoned
// upgrade or connect queued behind it is still reported.
func (s *Server) finishSessionEvents() {
	undelivered := map[*Session]bool{}
	finish := func(m pendingMsg) {
		switch m.kind {
		case msgUpgradeAbandoned:
			s.releaseSessionReservation()
			if s.onUpgradeAbandoned != nil {
				s.onUpgradeAbandoned(m.upgradeData)
			}
		case msgConnect:
			if !undelivered[m.sess] {
				undelivered[m.sess] = true
				if s.upgradeHooked && s.onUpgradeAbandoned != nil {
					s.onUpgradeAbandoned(m.sess.Data)
				}
			}
		case msgDisconnect:
			s.releaseSessionReservation()
		}
	}
	// Copied first: the next take reuses the slice it points into.
	tail := slices.Clone(s.msgPending)
	s.msgPending = nil
	for _, m := range tail {
		finish(m)
	}
	for {
		batch := s.takeSessionEvents()
		if len(batch) == 0 {
			return
		}
		for _, m := range batch {
			finish(m)
		}
		s.doneWithBatch(batch)
	}
}

// enqueueConnect is installed on the Listener as the OnConnect hook. It runs
// on the connection goroutine and pushes a connect event for tick-time dispatch.
func (s *Server) enqueueConnect(sess *Session) {
	s.enqueue(pendingMsg{kind: msgConnect, sess: sess})
}

// enqueuePayload detaches network-owned bytes before crossing to the tick queue.
func (s *Server) enqueuePayload(kind msgKind, sess *Session, data []byte) {
	cp := make([]byte, len(data))
	copy(cp, data)
	s.enqueue(pendingMsg{kind: kind, sess: sess, data: cp})
}

// enqueueMessage is installed on the Listener as the OnMessage hook. It runs
// on the connection goroutine, copies the payload, and pushes a message event
// for tick-time dispatch.
func (s *Server) enqueueMessage(sess *Session, data []byte) {
	s.enqueuePayload(msgMessage, sess, data)
}

// enqueueDatagram is installed on the Listener as the OnDatagram hook. It runs
// on the connection goroutine, copies the payload, and pushes a datagram event
// for tick-time dispatch.
func (s *Server) enqueueDatagram(sess *Session, data []byte) {
	s.enqueuePayload(msgDatagram, sess, data)
}

// enqueueReliableUnordered is installed on the Listener as the reliable unordered hook.
// It runs on the connection goroutine, copies the payload, and pushes a datagram event
// for tick-time dispatch.
func (s *Server) enqueueReliableUnordered(sess *Session, data []byte) {
	s.enqueuePayload(msgReliableUnordered, sess, data)
}

// enqueueReliableOrdered is installed on the Listener as the reliable ordered hook.
// It runs on the connection goroutine, copies the payload, and pushes a datagram event
// for tick-time dispatch.
func (s *Server) enqueueReliableOrdered(sess *Session, data []byte) {
	s.enqueuePayload(msgReliableOrdered, sess, data)
}

// enqueueEventualStateFeedback is installed on the Listener as the eventual
// state feedback hook. It runs on the connection goroutine and appends borrowed
// ACK/loss feedback directly into eventualFeedbackInbox for tick-time dispatch
// without allocating or contending on msgQueue.
func (s *Server) enqueueEventualStateFeedback(sess *Session, feedback []golemnet.EventualStateDelivery) {
	if len(feedback) == 0 || sess == nil {
		return
	}
	sid := sess.ID
	s.eventualFeedbackMu.Lock()
	for _, f := range feedback {
		s.eventualFeedbackInbox = append(s.eventualFeedbackInbox, sessionEventualFeedback{
			sessionID: sid,
			delivery:  f,
		})
	}
	s.eventualFeedbackQueued.Store(true)
	s.eventualFeedbackMu.Unlock()
}

// takeEventualFeedback swaps out all queued eventual-state feedback items in O(1).
func (s *Server) takeEventualFeedback() []sessionEventualFeedback {
	if !s.eventualFeedbackQueued.Load() {
		return nil
	}
	s.eventualFeedbackMu.Lock()
	batch := s.eventualFeedbackInbox
	s.eventualFeedbackInbox = s.eventualFeedbackSpare[:0]
	s.eventualFeedbackSpare = nil
	s.eventualFeedbackQueued.Store(false)
	s.eventualFeedbackMu.Unlock()
	return batch
}

// applyEventualFeedbackInbox applies all queued ACK/loss feedback on the tick goroutine.
func (s *Server) applyEventualFeedbackInbox() {
	batch := s.takeEventualFeedback()
	if len(batch) == 0 {
		return
	}
	if s.eventualTrackers != nil {
		var lastSID int64
		var lastTracker *eventualStateTracker
		for _, item := range batch {
			if item.sessionID != lastSID {
				lastSID = item.sessionID
				lastTracker = s.eventualTrackers[lastSID]
			}
			if lastTracker != nil {
				lastTracker.applySingleFeedback(item.delivery, s.reg, nil, s.eventualRemoved)
			}
		}
	}
	if cap(batch) <= eventualFeedbackRetainCap {
		s.eventualFeedbackMu.Lock()
		if cap(s.eventualFeedbackSpare) < cap(batch) {
			s.eventualFeedbackSpare = batch[:0]
		}
		s.eventualFeedbackMu.Unlock()
	}
}

// enqueueSpaceAck is installed on the Listener as the SpaceAck hook. It runs on
// the connection goroutine and stores the acknowledged transition counter for
// tick-time dispatch outside the bounded message queue (see storeSpaceAck).
func (s *Server) enqueueSpaceAck(sess *Session, transition uint64) {
	s.storeSpaceAck(sess.ID, transition)
}

// enqueueDisconnect is installed on the Listener as the OnDisconnect hook. It
// runs on the connection goroutine and pushes a disconnect event for tick-time
// dispatch. The listener always passes a non-nil *Session (see
// Listener.serveAcceptedSession); drainMessages relies on that invariant.
func (s *Server) enqueueDisconnect(sess *Session) {
	s.enqueue(pendingMsg{kind: msgDisconnect, sess: sess})
}

// drainMessages processes all queued session events in FIFO order on the tick
// goroutine, then the SpaceAcks stored meanwhile, then completes the space
// change preparations whose sessions are ready (space_prepare.go). Called once per tick before
// entity ticks so that handlers such as CreateEntity and DeleteEntity are safe
// without additional synchronization. EntityResync requests are answered by
// the replication pass instead (entity_resync.go).
func (s *Server) drainMessages() {
	for {
		batch := s.takeSessionEvents()
		if len(batch) == 0 {
			break
		}
		for i, m := range batch {
			s.msgPending = batch[i+1:]
			s.dispatchSessionEvent(m)
		}
		s.msgPending = nil
		s.doneWithBatch(batch)
	}
	if s.Partitioned() {
		s.worker.drainRoutes()
	}
	s.applyEventualFeedbackInbox()
	s.applySpaceAcks()
	s.drainPreparedSpaceChanges()
}

// dispatchSessionEvent runs the game hook for one queued session event.
func (s *Server) dispatchSessionEvent(m pendingMsg) {
	switch m.kind {
	case msgConnect:
		if s.Partitioned() {
			s.worker.routeSession(s.gateway.route(m.sess.ID))
		}
		if s.onConnect != nil {
			s.onConnect(m.sess)
		}
	case msgMessage:
		if s.onMessage != nil {
			s.onMessage(m.sess, m.data)
		}
	case msgDatagram:
		if s.onDatagram != nil {
			s.onDatagram(m.sess, m.data)
		}
	case msgReliableUnordered:
		if s.onReliableUnordered != nil {
			s.onReliableUnordered(m.sess, m.data)
		}
	case msgReliableOrdered:
		if s.onReliableOrdered != nil {
			s.onReliableOrdered(m.sess, m.data)
		}
	case msgDisconnect:
		// The session's terminal event: its reservation ends here.
		s.releaseSessionReservation()
		// Listener disconnect events always carry a non-nil *Session.
		if s.eventualTrackers != nil {
			delete(s.eventualTrackers, m.sess.ID)
		}
		if s.eventualDirtyTrackers != nil {
			delete(s.eventualDirtyTrackers, m.sess.ID)
		}
		if s.onDisconnect != nil {
			s.onDisconnect(m.sess)
		}
		// Avatar remains readable during onDisconnect; clean up after.
		// Reap spawned avatars and release retained bindings, including
		// any replacement made by the disconnect hook.
		s.cleanupAvatarOnDisconnect(m.sess.ID)
		s.cleanupVisibilityOnDisconnect(m.sess.ID)
	case msgUpgradeAbandoned:
		s.releaseSessionReservation()
		if s.Partitioned() {
			s = s.gateway.root
		}
		if s.onUpgradeAbandoned != nil {
			s.onUpgradeAbandoned(m.upgradeData)
		}
	}
}

// Run starts the game loop at the configured tick rate. When Addr is set it
// also starts the built-in transport server. Entity updates are
// auto-broadcast to all connected clients after each tick regardless of
// whether the built-in server or an external router is used.
//
// Each tick runs in order: OnTickStart, drain async completions/posts (combined
// AsyncCallbacksPerTick budget, round-robin starting with completions on the
// first drain and persisting preference across ticks), drain session-event
// queue (OnConnect / OnMessage / OnDisconnect), entity ticks, OnTick game
// logic, collision step, flush and broadcast, OnTickEnd.
//
// Run is single-use: a concurrent or later call returns ErrServerAlreadyRun.
// It always derives an internal run context for the listener, tick loop, and
// SubmitTask worker pool (independent of the caller context so Pond can be
// cancelled then StopAndWait). Cancellation linearizes shutdown in this order:
// stop accepting Post/SubmitTask (ErrServerNotRunning), cancel the run/worker
// context, wait for the Pond pool (queued-not-started tasks are not executed;
// running tasks receive cancellation), discard queued completions/posts, and
// mark stopped. No Post or SubmitTask completion callback runs after Run
// returns. Work that ignores context cancellation can delay return indefinitely.
//
// A SaveSnapshot, SaveSnapshotOnTick or SaveContentSnapshot capture that began
// on another goroutine before Run linearized lifecycleRunning finishes before
// Run starts the listener or the first tick; Run waits for it.
//
// If the caller context is already cancelled, Run linearizes stopping under
// lifeMu before the tick loop or Post/SubmitTask acceptance, then shuts down
// the independent run context and pool without entering the loop. Live caller
// cancellation is still linked through AfterFunc after acceptance opens.
//
// TaskStats / Server.TaskStats expose accept/reject, finish vs callback-executed,
// cancellation, panic, and approximate queue/worker gauges for this pipeline.
//
// Blocks until the internal context is cancelled or the loop fails.
// Returns ctx.Err() on clean shutdown.
func (s *Server) Run(ctx context.Context) error {
	if s.Partitioned() && s.worker != nil {
		return ErrPartitioned
	}
	runCtx, cancel := context.WithCancel(context.Background())
	s.lifeMu.Lock()
	if s.life != lifecycleCreated {
		s.lifeMu.Unlock()
		cancel()
		return ErrServerAlreadyRun
	}
	if s.Partitioned() {
		if err := s.gateway.validateWorkers(); err != nil {
			s.lifeMu.Unlock()
			cancel()
			return err
		}
	}
	s.runCancel = cancel
	s.startTaskPool(runCtx)
	// Deferred first so it runs last: after CloseSessions has waited for every
	// connection handler, no session event can follow.
	defer s.finishSessionEvents()
	if s.Partitioned() {
		defer s.gateway.shutdown()
	} else {
		defer s.listener.CloseSessions()
	}
	// Already-done caller contexts must not briefly expose lifecycleRunning:
	// context.AfterFunc schedules asynchronously when ctx is already cancelled.
	if err := ctx.Err(); err != nil {
		s.life = lifecycleStopping
		s.messagesStopped.Store(true)
		s.lifeMu.Unlock()
		defer s.finalizeLifecycle()
		return err
	}
	s.life = lifecycleRunning
	_ = s.eachRuntime(func(rt *spaceRuntime) error {
		if rt.navigation != nil {
			rt.navigation.start(runCtx)
		}
		return nil
	})
	s.lifeMu.Unlock()
	// Wait for snapshot captures that started before Run (see
	// preRunCaptureMu); later ones observe lifecycleRunning and queue.
	s.preRunCaptureMu.Lock()
	s.preRunCaptureMu.Unlock()

	// Stop accepting before cancelling workers when the caller context ends.
	stopAfter := context.AfterFunc(ctx, func() {
		s.markLifecycleStopping()
		cancel()
	})
	defer stopAfter()
	if s.config.LogReplicationStats {
		log.Print("golem: LogReplicationStats enabled (1 Hz; GOLEM_LOG_REPLICATION_STATS=1 or ServerConfig.LogReplicationStats)")
		var logger sync.WaitGroup
		logger.Go(func() { s.replicationStatsLoop(runCtx) })
		defer logger.Wait() // finalizeLifecycle cancels runCtx first, even on tick errors.
	}
	defer s.finalizeLifecycle()

	if s.config.Addr != "" {
		listenerErr := make(chan error, 1)
		go func() {
			err := s.listener.ListenAndServe(runCtx)
			listenerErr <- err
			if err != nil {
				s.markLifecycleStopping()
				cancel()
			}
		}()

		loopErr := s.runSimulations(runCtx)
		s.markLifecycleStopping()
		cancel()
		lErr := <-listenerErr

		if lErr != nil && errors.Is(loopErr, context.Canceled) {
			return fmt.Errorf("listener: %w", lErr)
		}
		return mapRunErr(loopErr, ctx)
	}
	return mapRunErr(s.runSimulations(runCtx), ctx)
}

// envLogReplicationStats reports whether the process environment requests
// replication batching / wire-size logs (1 Hz) without setting ServerConfig.
func envLogReplicationStats() bool {
	v := strings.TrimSpace(os.Getenv("GOLEM_LOG_REPLICATION_STATS"))
	if v == "" {
		return false
	}
	v = strings.ToLower(v)
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func (s *Server) runLoop(ctx context.Context) error {
	interval := time.Second / time.Duration(s.config.TickRate)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	dt := interval.Seconds()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := s.runTick(dt, interval); err != nil {
				return err
			}
		}
	}
}

// runTick runs one tick: callbacks, simulation, replication and snapshot
// requests, then records the tick's wall time.
func (s *Server) runTick(dt float64, interval time.Duration) error {
	if s.worker == nil {
		return ErrPartitioned
	}
	return s.worker.step(dt, interval)
}

// runBroadcastTick replicates entities when interest management is not enabled.
// The blind-vs-filtered decision is linearized under interestMu. When no
// visibility groups are assigned and every session's known set already matches
// the live public world, it uses the blind wrap-once fast path while still
// maintaining per-session known sets. Otherwise it computes per-session
// known-set diffs (enter/stay/exit). A visibility mutation after this decision
// takes effect on the next pass; interestMu is never held across sends.
func (s *Server) runBroadcastTick() error {
	clear(s.movementCovers)
	// Registered first so it runs last, after the replication observers.
	defer s.releaseHeldSessionEvents()
	result, err := s.reg.FlushAll()
	if err != nil {
		return err
	}
	// Observers run after sends; flushed masks and removal storage stay valid
	// until the next FlushAll.
	defer s.publishReplicationFrame(result)
	deltasFlushed := len(result.Deltas)
	live := s.reg.All()
	sessionIDs := s.sessionIDs()
	resyncs := s.takeEntityResyncs()

	s.interestMu.Lock()
	filter := s.shouldFilterBroadcastLocked(sessionIDs, live, len(resyncs) > 0)
	s.interestMu.Unlock()

	if filter {
		return s.runBroadcastTickFiltered(result, deltasFlushed, resyncs)
	}
	return s.runBroadcastTickBlind(result, deltasFlushed)
}

// shouldFilterBroadcastLocked reports whether broadcast replication must run
// the per-session known-set path. Pending EntityResync requests force it,
// since only per-session delivery answers them. Caller must hold interestMu.
func (s *Server) shouldFilterBroadcastLocked(sessionIDs []int64, live []Entity, resyncsPending bool) bool {
	if resyncsPending || s.spacesActiveLocked() {
		return true
	}
	if s.visibility.HasGroupedEntities() {
		return true
	}
	if s.hasPendingOwnershipRefreshLocked() {
		return true
	}
	if hasOwnerScopedEntities(live) {
		return true
	}
	liveCount := len(live)
	for _, sid := range sessionIDs {
		known := s.broadcastKnown[sid]
		if known == nil {
			if liveCount > 0 {
				return true
			}
			continue
		}
		if len(known) != liveCount {
			return true
		}
		for _, e := range live {
			if _, ok := known[e.EntityID()]; !ok {
				return true
			}
		}
	}
	return false
}

// runBroadcastTickBlind wraps updates once and sends them to each session when
// no visibility or ownership filtering or known-set reconciliation is needed.
// It updates known sets so later policy activation is transition-safe.
func (s *Server) runBroadcastTickBlind(result registry.FlushResult, deltasFlushed int) error {
	updates := newUpdateBatch(result)
	var streamUpdates [][]byte
	streamUpdates = append(streamUpdates, result.Spawns...)

	for i, id := range result.Removals {
		data, err := s.serializeRemoval(id, result.RemovalRevisions[i], removalDeleted)
		if err != nil {
			return err
		}
		updates = append(updates, data)
		streamUpdates = append(streamUpdates, data)
	}
	if s.usesDatagramStateUpdates() {
		s.clearEventualEntities(result.Removals)
	}

	ready := s.refreshReady
	s.refreshReady = false
	if len(updates) == 0 && !ready && !s.pendingMovementRetry() {
		s.cleanupVisibilityForRemovals(result.Removals)
		s.storeReplicationSnapshot(0, 0, 0, 0, deltasFlushed)
		return nil
	}
	// Finish reading the batch before giving the callback its own list.
	wrappedUpdates := make([][]byte, len(updates))
	for i, update := range updates {
		wrappedUpdates[i] = s.listener.Wrap(update)
	}
	if s.onUpdates != nil && len(updates) != 0 {
		s.publishUpdates(updates)
	}
	sessionIDs := s.sessionIDs()
	if !s.usesDatagramStateUpdates() {
		// Preserve transport-neutral frame validation even when the recipient
		// snapshot is empty or every snapshotted session disconnects.
		if _, err := golemnet.ReliableStreamWriteChunkCount(s.config.Transport, wrappedUpdates); err != nil {
			return err
		}
		var streamBatched, streamMsgs int
		for _, sessionID := range sessionIDs {
			transport, connected := s.listener.SessionTransport(sessionID)
			if !connected {
				continue
			}
			sent, err := s.sendReplicationStream(sessionID, transport, wrappedUpdates, countBeforeSend)
			if err != nil {
				if isDisconnectedSessionSend(err) {
					continue
				}
				return err
			}
			streamBatched += sent.streamBatchedFrames
			streamMsgs += sent.streamWireMsgs
		}
		s.applyBlindBroadcastKnown(sessionIDs, result.SpawnIDs, result.Removals)
		s.cleanupVisibilityForRemovals(result.Removals)
		s.storeReplicationSnapshot(streamBatched, streamMsgs, 0, 0, deltasFlushed)
		return nil
	}

	wrappedStreamUpdates := make([][]byte, len(streamUpdates))
	for i, update := range streamUpdates {
		wrappedStreamUpdates[i] = s.listener.Wrap(update)
	}
	var streamBatched, streamMsgs, datagramBatched, datagramMsgs int
	eventualCache := newEventualStateTickCache()
	eventualChanges := make([]eventualStateChange, 0, len(result.DeltaIDs))
	eventualPrepared := make([]eventualPreparedFrame, 0, len(result.DeltaIDs))
	if s.hasDatagramStateSessions(sessionIDs) {
		for _, id := range result.DeltaIDs {
			ch := s.eventualChangeForDelta(id)
			eventualChanges = append(eventualChanges, ch)
			prepared, err := s.eventualPreparedFrameForChange(ch)
			if err != nil {
				return err
			}
			eventualPrepared = append(eventualPrepared, prepared)
		}
	}
	for _, sessionID := range sessionIDs {
		transport, ok := s.listener.SessionTransport(sessionID)
		if !ok {
			continue
		}
		if transport != golemnet.TransportWebTransport {
			sent, err := s.sendReplicationStream(sessionID, transport, wrappedUpdates, countAfterSend)
			if err != nil {
				if isDisconnectedSessionSend(err) {
					continue
				}
				return err
			}
			streamBatched += sent.streamBatchedFrames
			streamMsgs += sent.streamWireMsgs
			continue
		}
		if len(wrappedStreamUpdates) > 0 {
			sent, err := s.sendReplicationStream(sessionID, transport, wrappedStreamUpdates, countAfterSend)
			if err != nil {
				if isDisconnectedSessionSend(err) {
					continue
				}
				return err
			}
			streamBatched += sent.streamBatchedFrames
			streamMsgs += sent.streamWireMsgs
		}
		tracker := s.eventualTracker(sessionID)
		for _, id := range result.SpawnIDs {
			tracker.refreshEntity(id)
		}
		var sendStats eventualStateSendStats
		var err error
		if !tracker.hasDirty() {
			sendStats, err = s.sendPreparedEventualStateFrames(sessionID, tracker, eventualPrepared)
		} else {
			for _, ch := range eventualChanges {
				tracker.markDirtyChange(ch)
			}
			sendStats, err = s.sendEventualState(sessionID, tracker, eventualCache)
		}
		if err == nil {
			err = tracker.sendRefreshMarker(&sendStats)
		}
		if err != nil {
			return err
		}
		streamBatched += sendStats.streamBatchedFrames
		streamMsgs += sendStats.streamWireMsgs
		datagramBatched += sendStats.datagramBatchedFrames
		datagramMsgs += sendStats.datagramWirePayloads
	}
	s.applyBlindBroadcastKnown(sessionIDs, result.SpawnIDs, result.Removals)
	s.cleanupVisibilityForRemovals(result.Removals)
	s.storeReplicationSnapshot(streamBatched, streamMsgs, datagramBatched, datagramMsgs, deltasFlushed)
	return nil
}

// runBroadcastTickFiltered performs per-session known-set replication when
// visibility groups, owner-scoped payloads, ownership refreshes or
// EntityResync requests require it.
func (s *Server) runBroadcastTickFiltered(result registry.FlushResult, deltasFlushed int, resyncs map[int64]map[int64]struct{}) error {
	defer s.replicationScratch.reset()
	tick, err := s.prepareReplicationTick(result)
	if err != nil {
		return err
	}
	tick.entityResyncs = resyncs
	// Capture before the callback so a disconnected recipient can lose known state.
	sessionIDs := s.sessionIDs()
	if err := s.prepareEventualFrames(tick, sessionIDs); err != nil {
		return err
	}
	s.publishFilteredUpdates(result)
	// Read after OnUpdates, which may create, delete or move entities. Entity
	// spaces change only on this goroutine, so plain holds for the pass. The
	// reused buffer keeps this read allocation-free; while every entity is in
	// space 0 the registry fills it without space lookups.
	tick.spaced = s.reg.AppendSpaced(tick.spaced[:0])
	live, plain := tick.spaced, !s.reg.SpacesInUse()
	defer tick.releaseSpaced()
	s.interestMu.Lock()
	ownershipPending := s.snapshotOwnershipRefreshLocked()
	s.interestMu.Unlock()
	var total eventualStateSendStats
	for _, sid := range sessionIDs {
		transport, connected := s.listener.SessionTransport(sid)
		if !connected {
			s.clearBroadcastKnownSession(sid)
			continue
		}
		diff, plan := s.computeBroadcastDiff(sid, live, plain)
		sent, disconnected, err := s.deliverReplicationDiff(sid, transport, diff, tick, ownershipPending, replicationVisibility, plan)
		total.add(sent)
		if err != nil {
			return err
		}
		if disconnected {
			s.clearBroadcastKnownSession(sid)
		}
	}
	s.cleanupVisibilityForRemovals(result.Removals)
	s.storeReplicationSnapshot(total.streamBatchedFrames, total.streamWireMsgs, total.datagramBatchedFrames, total.datagramWirePayloads, deltasFlushed)
	return nil
}

// sendSessionEventualState sends this tick's per-session eventual changes,
// merging into any requeued tracker dirty state when present.
func (s *Server) sendSessionEventualState(
	sessionID int64,
	eventualDirty []eventualStateChange,
	eventualDirectFrames []eventualPreparedFrame,
	eventualCache *eventualStateTickCache,
) (eventualStateSendStats, error) {
	tracker := s.eventualTracker(sessionID)
	if len(eventualDirty) > 0 && tracker.hasDirty() {
		for _, ch := range eventualDirty {
			tracker.markDirtyChange(ch)
		}
		return s.sendEventualState(sessionID, tracker, eventualCache)
	}
	if len(eventualDirectFrames) > 0 {
		return s.sendPreparedEventualStateFrames(sessionID, tracker, eventualDirectFrames)
	}
	if len(eventualDirty) > 0 {
		return s.sendEventualStateChanges(sessionID, tracker, eventualCache, eventualDirty)
	}
	return s.sendEventualState(sessionID, tracker, eventualCache)
}

// clearBroadcastKnownSession drops broadcast known state for a session that
// disconnected after enter/exit decisions were applied but before sends completed.
func (s *Server) clearBroadcastKnownSession(sessionID int64) {
	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	delete(s.broadcastKnown, sessionID)
}

// computeBroadcastDiff updates broadcast known state for sessionID and returns
// its enter/stay/exit diff with the session's space plan. Known transitions are
// accepted here (queued sends count as known), matching interest-mode
// semantics. Only entities in the session's space are desired; the announced
// space changes under the same lock as the known set. plain reports that no
// entity is outside space 0 (Registry.SpacesInUse was false after live was
// read): every live entity is then in space 0, so a session planned into
// another space desires nothing and no per-entity space is compared.
func (s *Server) computeBroadcastDiff(sessionID int64, live []registry.SpacedEntity, plain bool) (interest.Diff, sessionSpacePlan) {
	s.interestMu.Lock()
	defer s.interestMu.Unlock()

	var (
		diff interest.Diff
		plan sessionSpacePlan
	)
	if s.spacesActiveLocked() {
		plan = s.planSessionSpaceLocked(sessionID, s.fallbackSessionSpaceLocked(sessionID))
		diff.Space = plan.space
	}

	known := s.broadcastKnown[sessionID]
	if known == nil {
		known = make(map[int64]struct{})
		s.broadcastKnown[sessionID] = known
	}

	var desired map[int64]struct{}
	switch {
	case !plain:
		desired = make(map[int64]struct{}, len(live))
		for _, se := range live {
			id := se.Entity.EntityID()
			if se.Space == plan.space && s.visibility.Allows(sessionID, id) {
				desired[id] = struct{}{}
			}
		}
	case plan.space == 0:
		desired = make(map[int64]struct{}, len(live))
		for _, se := range live {
			id := se.Entity.EntityID()
			if s.visibility.Allows(sessionID, id) {
				desired[id] = struct{}{}
			}
		}
	}

	for id := range desired {
		if _, ok := known[id]; ok {
			diff.Stayed = append(diff.Stayed, id)
		} else {
			diff.Entered = append(diff.Entered, id)
			known[id] = struct{}{}
		}
	}
	for id := range known {
		if _, ok := desired[id]; !ok {
			diff.Exited = append(diff.Exited, id)
			delete(known, id)
		}
	}
	return diff, plan
}

// applyBlindBroadcastKnown incrementally maintains broadcast known sets on the
// blind fast path: add successful spawn IDs, remove despawned IDs.
func (s *Server) applyBlindBroadcastKnown(sessionIDs, spawnIDs, removalIDs []int64) {
	if len(sessionIDs) == 0 {
		return
	}
	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	for _, sid := range sessionIDs {
		known := s.broadcastKnown[sid]
		if known == nil {
			known = make(map[int64]struct{})
			s.broadcastKnown[sid] = known
		}
		for _, id := range spawnIDs {
			known[id] = struct{}{}
		}
		for _, id := range removalIDs {
			delete(known, id)
		}
	}
}

// cleanupVisibilityForRemovals drops group assignments after recipients have
// been given removal decisions for the tick.
func (s *Server) cleanupVisibilityForRemovals(removalIDs []int64) {
	if len(removalIDs) == 0 {
		return
	}
	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	for _, id := range removalIDs {
		if s.visibility.EntityGroup(id) == "" {
			continue
		}
		if _, retired := s.retiredGroups[id]; !retired {
			// A group assigned since deletion belongs to the replacement.
			if _, live := s.reg.Get(id); live {
				continue
			}
		}
		delete(s.retiredGroups, id)
		s.visibility.RemoveEntity(id)
	}
}

// cleanupVisibilityOnDisconnect clears session group membership, broadcast
// known state and session space state, and marks the session closed so a
// later SetSessionSpace cannot store state for it again. Interest FOI cleanup
// remains in cleanupAvatarOnDisconnect.
func (s *Server) cleanupVisibilityOnDisconnect(sessionID int64) {
	s.interestMu.Lock()
	s.visibility.RemoveSession(sessionID)
	delete(s.broadcastKnown, sessionID)
	s.clearSessionSpaceLocked(sessionID)
	s.closedSessions[sessionID] = struct{}{}
	closed := make([]int64, 0, len(s.closedSessions))
	for sid := range s.closedSessions {
		closed = append(closed, sid)
	}
	s.interestMu.Unlock()

	// The listener drops a session after its disconnect hook, so this cleanup
	// can run while the listener still lists it. Once the listener has dropped
	// a session, its own lookup refuses the session and the mark can go.
	gone := closed[:0]
	for _, sid := range closed {
		if _, listed := s.listener.SessionTransport(sid); !listed {
			gone = append(gone, sid)
		}
	}
	if len(gone) == 0 {
		return
	}
	s.interestMu.Lock()
	for _, sid := range gone {
		delete(s.closedSessions, sid)
	}
	s.interestMu.Unlock()
}

// entitySnapshotForSession returns connect-time entity frames visible to
// sessionID under a point-in-time visibility policy. Allowed entity IDs are
// selected under interestMu, then the mutex is released before FullUpdate and
// Listener writes. The current owner receives authoritative full state; every
// other recipient receives PublicFullUpdate when the entity is owner-scoped.
// A later public→grouped mutation does not revoke frames already selected;
// successful snapshot IDs become known and can be removed on the next
// replication pass. Provider/write failures never commit known state.
func (s *Server) entitySnapshotForSession(sessionID int64) ([]golemnet.EntitySnapshot, error) {
	// While every entity is in space 0 the plain list needs no per-entity
	// space. The recheck catches an entity that left space 0 during the read:
	// the registry updates SpacesInUse under the lock All() reads with.
	var (
		plain  []Entity
		spaced []registry.SpacedEntity
	)
	if !s.reg.SpacesInUse() {
		plain = s.reg.All()
		if s.reg.SpacesInUse() {
			plain = nil
		}
	}
	if plain == nil {
		spaced = s.reg.AppendSpaced(nil)
	}
	allowed := make([]Entity, 0, len(plain)+len(spaced))
	s.interestMu.Lock()
	// The announced space is 0 at connect; later space changes arrive as a
	// replication transition. With the plain list every entity is in space 0.
	space := s.sentSpace[sessionID]
	if spaced != nil {
		for _, se := range spaced {
			if se.Space == space && s.visibility.Allows(sessionID, se.Entity.EntityID()) {
				allowed = append(allowed, se.Entity)
			}
		}
	} else if space == 0 {
		for _, e := range plain {
			if s.visibility.Allows(sessionID, e.EntityID()) {
				allowed = append(allowed, e)
			}
		}
	}
	s.interestMu.Unlock()

	out := make([]golemnet.EntitySnapshot, 0, len(allowed))
	for _, e := range allowed {
		id := e.EntityID()
		data, err := s.fullUpdateForSession(e, sessionID)
		if err != nil {
			return nil, fmt.Errorf("snapshotting entity %d (%s): %w", id, e.TypeName(), err)
		}
		out = append(out, golemnet.EntitySnapshot{EntityID: id, Data: data})
	}
	return out, nil
}

// commitBroadcastSnapshotKnown seeds the broadcast known set after every
// connect snapshot entity frame has been written successfully.
func (s *Server) commitBroadcastSnapshotKnown(sessionID int64, entityIDs []int64) {
	s.interestMu.Lock()
	defer s.interestMu.Unlock()
	known := make(map[int64]struct{}, len(entityIDs))
	for _, id := range entityIDs {
		known[id] = struct{}{}
	}
	s.broadcastKnown[sessionID] = known
}

// snapshotInterestDiffs preserves this pass across concurrent FOI removals.
// The manager deletes the map entry on removal. Only the next tick can
// rewrite a retained diff or its slices.
func (s *Server) snapshotInterestDiffs(in map[int64]*interest.Diff) map[int64]*interest.Diff {
	if s.tickDiffs == nil {
		s.tickDiffs = make(map[int64]*interest.Diff, len(in))
	}
	clear(s.tickDiffs)
	for sid, d := range in {
		s.tickDiffs[sid] = d
	}
	return s.tickDiffs
}

// The diff helper can take over this critical section for a large stream pass.
func (s *Server) endInterestPass(diffs map[int64]*interest.Diff) {
	if s.Partitioned() {
		s.worker.prepareAudiences(diffs)
	}
	// Freeze retry eligibility with the diff, before OnUpdates or a
	// concurrent RemoveFOI can change the live session membership.
	for sid, tracker := range s.eventualDirtyTrackers {
		tracker.frozenRetries = s.interest.ViewFrozen(sid)
	}
	s.interestMu.Unlock()
}

// runInterestTick performs per-session interest-filtered sends.
func (s *Server) runInterestTick() (err error) {
	clear(s.movementCovers)
	// Registered first so it runs last, after the replication observers.
	defer s.releaseHeldSessionEvents()
	defer func() { s.finishMovementViews(err == nil) }()
	// Taken before the diffs: every request names an entity the session knew
	// no later than this pass's known-set decision.
	resyncs := s.takeEntityResyncs()

	s.interestMu.Lock()
	s.interest.UpdateGrid(s.reg)
	if s.Partitioned() {
		// Also finish partial submissions and the parallel stream path,
		// which bypasses finishInterestPass and only defers stayed deltas.
		defer s.worker.commitAudienceEnters()
		s.worker.resetReusedIDs()
		for sid, known := range s.worker.restoreKnown {
			s.worker.filterArrival(sid, known)
			s.interest.RestoreKnown(sid, known)
		}
	}
	var allow func(sessionID, entityID int64) bool
	if s.visibility.HasGroupedEntities() {
		allow = s.visibility.Allows
	}
	spacesActive := s.spacesActiveLocked()
	resuming := s.interest.ResumingViewsWhere(s.needsMovementRepair)
	hasOrphans := len(s.foiOrphanKnown) > 0 || s.Partitioned() && len(s.worker.restoreKnown) > 0
	if len(resuming) == 0 && !spacesActive && (!hasOrphans || s.onlyWorkerArrivals()) {
		ownershipPending := s.snapshotOwnershipRefreshLocked()
		needStayedIDs := len(ownershipPending) > 0 || len(resyncs) > 0
		if s.usesDatagramStateUpdates() && (s.onUpdates != nil || s.listener.HasWebSocketSessions()) {
			needStayedIDs = true
		}
		s.diffArena.NeedStayedIDs = needStayedIDs
		var pass *workerDiffPass
		if w := s.worker; w != nil && w.partition != nil && allow == nil &&
			!s.usesDatagramStateUpdates() && s.onUpdates == nil && !s.hasReplicationObservers() &&
			len(w.ordered) >= 256 && s.reg.AllDirectReporters() {
			pass = &w.diffPass
			pass.slots = s.interest.SlotCapacity()
			pass.ready.Add(1)
			go w.computeStreamDiff(hasOrphans)
		} else {
			s.interest.ComputeDiffsInto(&s.diffArena, allow)
			if hasOrphans {
				pass = &s.worker.diffPass
				pass.slots = s.interest.SlotCapacity()
				pass.arrivals = s.reconcileArrivalsLocked()
			}
			s.endInterestPass(nil)
		}
		return s.deliverInterestArenaTick(ownershipPending, resyncs, pass)
	}

	computed := s.interest.ComputeDiffsFiltered(allow)
	for _, sid := range resuming {
		s.resumeMovementView(sid, computed[sid])
	}
	// A displaced player must forget the old view even in a lobby with no FOI.
	for sid := range s.exitAvatarView {
		if computed[sid] == nil {
			computed[sid] = &interest.Diff{Space: s.fallbackSessionSpaceLocked(sid)}
		}
		delete(s.exitAvatarView, sid)
	}
	if s.Partitioned() {
		for sid := range s.worker.restoreKnown {
			if d := computed[sid]; d != nil {
				d.Entered, _ = s.appendArrivalLocked(d.Entered[:0], sid)
				d.Stayed = nil
			}
			delete(s.worker.restoreKnown, sid)
		}
	}
	// Plans are made with the known-set decisions so the announced space and
	// the known set change together.
	var spacePlans map[int64]sessionSpacePlan
	if spacesActive {
		spacePlans = s.planInterestSpacesLocked(computed)
	}
	diffs := s.snapshotInterestDiffs(computed)
	// Sessions with an FOI again exit what they kept from a removed FOI.
	orphanRevisions := s.takeFOIOrphansLocked(diffs)
	ownershipPending := s.snapshotOwnershipRefreshLocked()
	s.endInterestPass(diffs)
	// Before onUpdates can send events: switching sessions hold their events
	// until their transition frames are queued.
	s.beginSpaceTransitionEvents(spacePlans)
	result, err := s.reg.FlushAll()
	if err != nil {
		return err
	}
	defer s.publishReplicationFrame(result)
	defer s.replicationScratch.reset()
	tick, err := s.prepareReplicationTick(result)
	if err != nil {
		return err
	}
	tick.entityResyncs = resyncs
	s.publishFilteredUpdates(result)
	sessionIDs := s.sessionIDs()
	if err := s.prepareEventualFrames(tick, sessionIDs); err != nil {
		return err
	}
	var total eventualStateSendStats
	for _, sid := range sessionIDs {
		transport, connected := s.listener.SessionTransport(sid)
		plan := spacePlans[sid]
		if !connected {
			if plan.transition != 0 {
				s.finishSpaceAnnouncement(sid)
			}
			continue
		}
		diff, ok := diffs[sid]
		if !ok {
			if !spacesActive {
				continue
			}
			// Sessions without an FOI know no entities but still learn about
			// space changes through a transition that only removes what they
			// knew when their FOI was removed.
			plan = s.planSessionWithoutFOI(sid)
			if plan.transition == 0 {
				continue
			}
			diff = &interest.Diff{Space: plan.space}
			for id := range plan.orphanRevisions {
				diff.Exited = append(diff.Exited, id)
			}
		} else if revisions := orphanRevisions[sid]; revisions != nil {
			plan.orphanRevisions = revisions
		}
		s.stageMovementDiff(sid, diff.Exited, result.MovementResets, diff.Stayed, nil)
		sent, disconnected, err := s.deliverReplicationDiff(sid, transport, *diff, tick, ownershipPending, replicationFOI, plan)
		total.add(sent)
		if err != nil {
			return err
		}
		if disconnected {
			continue
		}
	}
	s.finishInterestPass(&result, total, len(result.Deltas))
	return nil
}

// finishInterestPass runs only after successful delivery. The stream arena
// can flush deltas straight to slots without populating result.Deltas.
func (s *Server) finishInterestPass(result *registry.FlushResult, total eventualStateSendStats, deltasFlushed int) {
	if s.Partitioned() {
		s.worker.commitAudienceEnters() // before replication observers
	}
	s.recordOrphanRemovals(result)
	s.cleanupVisibilityForRemovals(result.Removals)
	s.storeReplicationSnapshot(total.streamBatchedFrames, total.streamWireMsgs, total.datagramBatchedFrames, total.datagramWirePayloads, deltasFlushed)
}

// prepareDeltaSlots starts a new stream pass. Default wrapping needs the
// tables before flushing, custom wrapping fills them after building frames.
func (s *Server) prepareDeltaSlots(slotCap int) (uint32, []registry.SlotDeltaHot, []registry.SlotDeltaOwner) {
	if len(s.slotHot) < slotCap {
		s.spawnGen = make([]uint32, slotCap)
		s.slotHot = make([]registry.SlotDeltaHot, slotCap)
		s.slotOwner = make([]registry.SlotDeltaOwner, slotCap)
	}
	s.deltaTickGen++
	if s.deltaTickGen == 0 {
		clear(s.spawnGen)
		s.deltaTickGen = 1
	}
	clear(s.slotHot)
	return s.deltaTickGen, s.slotHot, s.slotOwner
}

// prepareCompactDeltaSlots advances the compact slot generation counter and
// grows dense compact slot tables on demand without clearing them per tick.
func (s *Server) prepareCompactDeltaSlots() (int, uint32, []registry.SlotCompactHot, []registry.SlotCompactOwner) {
	slotCap := s.interest.SlotCapacity()
	if len(s.slotCompactHot) < slotCap {
		s.slotCompactHot = make([]registry.SlotCompactHot, slotCap)
		s.slotCompactOwner = make([]registry.SlotCompactOwner, slotCap)
	}
	if len(s.spawnGen) < slotCap {
		s.spawnGen = make([]uint32, slotCap)
	}
	s.compactTickGen++
	if s.compactTickGen == 0 {
		clear(s.slotCompactHot)
		clear(s.spawnGen)
		s.compactTickGen = 1
	}
	return slotCap, s.compactTickGen, s.slotCompactHot, s.slotCompactOwner
}

// deliverInterestDatagramArenaTick is the zero-allocation single-space
// datagram fast path: dirty entities flush compact length-prefixed records
// straight into a pooled refcounted tickSlab indexed by dense interest slots,
// and WebTransport sessions enqueue pointer-free SlabFrame descriptors via
// batched StreamWakes without per-session buffer allocations, map lookups, or
// redundant byte copies.
func (s *Server) deliverInterestDatagramArenaTick(ownershipPending map[int64]ownershipRefresh, resyncs map[int64]map[int64]struct{}, arrivals map[int64]map[int64]uint64) error {
	slab := s.acquireTickSlab()
	defer slab.Release()

	defaultWrap := s.listener.UsesDefaultEntityWrapper()
	maxDatagramPayload := golemnet.MovementPayloadBudget(s.movementBatch != 0)
	hasObservers := s.hasReplicationObservers()
	slotCap, tickGen, slotHot, slotOwner := s.prepareCompactDeltaSlots()

	var (
		deltasFlushed int
		err           error
	)
	slab.buf, s.flushedCompactMeta, deltasFlushed, err = s.reg.FlushAllCompactAt(
		&s.flushResult, slab.buf, maxDatagramPayload, hasObservers,
		tickGen, slotHot, slotOwner, s.flushedCompactMeta[:0], s.movementBatch,
	)
	if err != nil {
		s.flushResult.Reset()
		s.flushedCompactMeta = s.flushedCompactMeta[:0]
		return err
	}

	scratch := &s.replicationScratch
	scratch.init()
	s.eventualCache.reset()
	// Registered after slab.Release() so observers run before the slab is released.
	defer func() {
		clear(s.sessionEntries)
		s.sessionEntries = s.sessionEntries[:0]
		scratch.reset()
		s.eventualCache.reset()
		if hasObservers {
			s.publishReplicationFrame(s.flushResult)
		}
		s.flushResult.Reset()
		s.flushedCompactMeta = s.flushedCompactMeta[:0]
	}()

	result := s.flushResult

	// Index any unbound or polled compact deltas into the dense slot table.
	for i := range s.flushedCompactMeta {
		dm := &s.flushedCompactMeta[i]
		slot := dm.InterestSlot
		if uint(slot) >= uint(slotCap) {
			var ok bool
			slot, ok = s.interest.LookupSlot(dm.ID)
			if !ok {
				continue
			}
		}
		slotHot[slot] = registry.SlotCompactHot{
			Gen:          tickGen,
			AuthOff:      dm.AuthOff,
			AuthLenFlags: registry.PackSlotCompactFlags(dm.AuthLen, dm.Fallback, dm.HasOwnerDiff, dm.HasPub),
			ID:           dm.ID,
			Mask:         dm.Mask,
		}
		if dm.HasOwnerDiff {
			slotOwner[slot] = registry.SlotCompactOwner{
				PubMask: dm.PubMask,
				PubOff:  dm.PubOff,
				PubLen:  dm.PubLen,
			}
		}
	}

	if deltasFlushed != 0 {
		s.prepareReplicaCompacts(slab, tickGen)
	}
	hasSpawns := len(result.SpawnIDs) > 0
	hasStayedSpawns := false
	if hasSpawns {
		spawnGen := s.spawnGen
		for i, id := range result.SpawnIDs {
			data := result.Spawns[i]
			scratch.spawnData[id] = data
			scratch.wrappedFull[id] = s.listener.Wrap(data)
			if slot, ok := s.interest.LookupSlot(id); ok {
				if !s.interest.IsFreshThisTick(slot) {
					spawnGen[slot] = tickGen
					hasStayedSpawns = true
				}
			}
		}
	}

	if len(result.Removals) > 0 {
		var removalSlab *tickSlab
		if defaultWrap {
			removalSlab = slab
		}
		if err := s.prepareRemovals(&result, removalSlab); err != nil {
			return err
		}
	}

	entries := s.appendSessions(s.sessionEntries[:0])
	s.sessionEntries = entries

	tick := &replicationTick{
		replicationScratch: scratch,
		eventualCache:      &s.eventualCache,
		entityResyncs:      resyncs,
	}
	if defaultWrap {
		tick.slab = slab
	}

	arena := &s.diffArena
	sessions := arena.Sessions
	hasOwnership := len(ownershipPending) > 0
	hasResyncs := len(resyncs) > 0
	spawnGen := s.spawnGen

	var wakes golemnet.StreamWakes
	defer wakes.Flush()

	var total eventualStateSendStats
	streamFrames := scratch.streamFrames[:0]
	fallbackStreamFrames := s.eventualScratch.streamFrames[:0]
	pendingChanges := s.eventualScratch.pendingChanges[:0]
	slabFrames := slab.frames[:0]
	defer func() {
		clear(streamFrames)
		clear(fallbackStreamFrames)
		scratch.streamFrames = streamFrames[:0]
		s.eventualScratch.streamFrames = fallbackStreamFrames[:0]
		s.eventualScratch.pendingChanges = pendingChanges[:0]
		slab.frames = slabFrames
	}()

	preRetained := int32(0)
	retainedUsed := int32(0)
	if len(entries) > 0 {
		preRetained = int32(len(entries))
		slab.RetainN(preRetained)
		defer func() {
			if unused := preRetained - retainedUsed; unused > 0 {
				slab.ReleaseN(unused)
			}
		}()
	}
	takeSlabRef := func() golemnet.Releaser {
		if retainedUsed < preRetained {
			retainedUsed++
		} else {
			slab.Retain()
		}
		return slab
	}

	si := 0
	for i := range entries {
		entry := &entries[i]
		sid := entry.ID
		for si < len(sessions) && sessions[si].SessionID < sid {
			si++
		}
		if si >= len(sessions) || sessions[si].SessionID != sid {
			continue
		}
		span := &sessions[si]
		si++

		stayedSlots := span.StayedDirect
		if stayedSlots == nil && span.StayStart < span.StayEnd {
			stayedSlots = arena.StayedSlots[span.StayStart:span.StayEnd]
		}
		if span.ExitStart != span.ExitEnd || len(result.MovementResets) != 0 {
			s.stageMovementDiff(sid, arena.Exited[span.ExitStart:span.ExitEnd], result.MovementResets, nil, stayedSlots)
		}

		// Spawns need the full view. For deltas, skip the quiet prefix before
		// indexing in-flight packets, including when only other views changed.
		spawnSlots := stayedSlots
		if deltasFlushed == 0 {
			stayedSlots = nil
		} else {
			for len(stayedSlots) != 0 && slotHot[stayedSlots[0]].Gen != tickGen {
				stayedSlots = stayedSlots[1:]
			}
		}

		isWT := entry.Transport == golemnet.TransportWebTransport
		maxDatagramPayload := golemnet.MovementPayloadBudget(s.movementBatch != 0 && entry.Session.MovementSamples())
		var tracker *eventualStateTracker
		var outstanding *outstandingMaskIndex
		if isWT {
			tracker = s.eventualTracker(sid)
		}

		fStart := len(slabFrames)
		pendingChanges = pendingChanges[:0]
		pendingBytes := 0
		var compactReplicas replicaVolume

		disconnected := false

		flushDatagram := func() error {
			if len(pendingChanges) == 0 {
				return nil
			}
			token := s.nextEventualStateToken()
			owner := takeSlabRef()
			if err := wakes.SendMovementSlabPrevalidated(entry.Session, token, slab.buf, slabFrames[fStart:len(slabFrames)], owner, s.movementBatch); err != nil {
				if isDisconnectedSessionSend(err) {
					disconnected = true
					return nil
				}
				return err
			}
			tracker.markSent(token, pendingChanges)
			s.commitCompact(compactReplicas, 0)
			compactReplicas = replicaVolume{}
			total.datagramBatchedFrames += len(pendingChanges)
			total.datagramWirePayloads++
			pendingChanges = pendingChanges[:0]
			fStart = len(slabFrames)
			pendingBytes = 0
			return nil
		}

		// Zero-copy pointer-free SlabFrame fast path for steady-state WebTransport
		// sessions with only stayed compact deltas and no requeued loss state.
		steady := isWT && span.EnterStart == span.EnterEnd && span.ExitStart == span.ExitEnd &&
			!hasOwnership && !hasResyncs && !hasStayedSpawns && !tracker.hasDirty() && !tracker.receiptNeeded
		if steady {
			if len(stayedSlots) == 0 {
				continue
			}
			outstanding = s.outstandingMasks(tracker)
			if cap(slabFrames)-fStart < len(stayedSlots) {
				slabFrames = slices.Grow(slabFrames, len(stayedSlots))
			}
			// A full packet is still a steady-state session. Only leave this
			// loop for records that need recipient-specific resolution.
			needGeneral := false
			for i, slot := range stayedSlots {
				sh := &slotHot[slot]
				if sh.Gen != tickGen {
					continue
				}
				flags := sh.AuthLenFlags
				fLen := int(flags & registry.SlotDeltaLenMask)
				if flags&(registry.SlotCompactFallback|registry.SlotCompactHasOwnerDiff) != 0 ||
					outstanding != nil && s.movementOverlap(sh.ID, sh.Mask, outstanding.mask(sh.ID))&^sh.Mask != 0 || tracker.needsStream(sh.ID, sh.Mask) {
					// Keep the unpublished prefix. This path has no visibility or
					// ownership changes to reconcile before packing the suffix.
					stayedSlots = stayedSlots[i:]
					needGeneral = true
					break
				}
				if pendingBytes+fLen > maxDatagramPayload {
					if err := flushDatagram(); err != nil {
						return err
					}
					if disconnected {
						break
					}
				}
				slabFrames = append(slabFrames, golemnet.SlabFrame{Off: sh.AuthOff, Len: uint32(fLen)})
				pendingChanges = append(pendingChanges, eventualStateChange{id: sh.ID, mask: sh.Mask})
				pendingBytes += fLen
				if flags&replicaSlot != 0 {
					compactReplicas.add(fLen)
				}
			}
			if disconnected {
				continue
			}
			if !needGeneral {
				if err := flushDatagram(); err != nil {
					return err
				}
				continue
			}
		}

		// General arena path: handles enters, exits, stayed spawns, ownership
		// refreshes, EntityResyncs, owner-diff fields, multi-datagram sessions,
		// packet-loss retries, oversized/custom fallbacks, and racing WS clients.
		clear(streamFrames)
		streamFrames = streamFrames[:0]
		var streamReplicas replicaStreamBatch

		if span.EnterStart < span.EnterEnd {
			for _, id := range arena.Entered[span.EnterStart:span.EnterEnd] {
				if isWT {
					if _, retained := arrivals[sid][id]; retained {
						tracker.refreshEntity(id)
					} else {
						tracker.clearEntity(id)
					}
				}
				_, retained := arrivals[sid][id]
				data, ok, err := s.movementFull(sid, id, scratch.spawnData, scratch.wrappedFull, scratch.wrappedPublicFull, tick.slab, retained)
				if err != nil {
					return fmt.Errorf("full update for entity %d entering %s: %w", id, replicationFOI, err)
				}
				if ok {
					streamFrames = append(streamFrames, data)
					streamReplicas.record(s, id, replicaInitial, len(data))
				}
			}
		}

		if hasStayedSpawns && len(spawnSlots) > 0 {
			for _, slot := range spawnSlots {
				if spawnGen[slot] == tickGen {
					for _, id := range result.SpawnIDs {
						if sSlot, ok := s.interest.LookupSlot(id); ok && sSlot == slot {
							if isWT {
								tracker.refreshEntity(id)
							}
							data, ok, err := s.movementFull(sid, id, scratch.spawnData, scratch.wrappedFull, scratch.wrappedPublicFull, tick.slab, true)
							if err != nil {
								return err
							}
							if ok {
								streamFrames = append(streamFrames, data)
								streamReplicas.record(s, id, replicaAuthority, len(data))
							}
							break
						}
					}
				}
			}
		}

		if !isWT && len(stayedSlots) > 0 {
			// Rare race: WebSocket session connected after HasWebSocketSessions().
			for _, slot := range stayedSlots {
				sh := &slotHot[slot]
				if sh.Gen != tickGen {
					continue
				}
				data, ok, err := s.streamDeltaForCompactSlot(sid, sh.ID, sh.Mask, scratch.wrappedDeltas, scratch.wrappedPublicDelta)
				if err != nil {
					return err
				}
				if ok {
					streamFrames = append(streamFrames, data)
					streamReplicas.record(s, sh.ID, 0, len(data))
				}
			}
		}

		if span.ExitStart < span.ExitEnd {
			for _, id := range arena.Exited[span.ExitStart:span.ExitEnd] {
				if isWT {
					tracker.clearEntity(id)
				}
				data, err := s.wrappedExitWithFallback(tick, id, replicationFOI, arrivals[sid])
				if err != nil {
					return err
				}
				streamFrames = append(streamFrames, data)
			}
		}

		if hasOwnership {
			var err error
			streamFrames, err = s.appendOwnershipRefreshFrames(sid, ownershipPending, arena.Stayed[span.StayStart:span.StayEnd], scratch.wrappedFull, scratch.wrappedPublicFull, streamFrames)
			if err != nil {
				return err
			}
		}
		if hasResyncs && isWT {
			var err error
			streamFrames, err = s.appendEntityResyncFrames(sid, resyncs[sid], arena.Stayed[span.StayStart:span.StayEnd], tick, streamFrames, &streamReplicas)
			if err != nil {
				return err
			}
		}

		if len(streamFrames) > 0 {
			chunks, err := golemnet.ValidateAndCountReliableStreamBatch(entry.Transport, streamFrames)
			if err != nil {
				return err
			}
			owner := takeSlabRef()
			if err := entry.Session.SendBatchOwnedPrevalidated(streamFrames, owner); err != nil {
				if isDisconnectedSessionSend(err) {
					continue
				}
				return err
			}
			if span.EnterStart < span.EnterEnd {
				s.audienceSpawnsQueued(sid)
			}
			streamReplicas.commit(s)
			total.streamBatchedFrames += len(streamFrames)
			total.streamWireMsgs += chunks
		}

		if !isWT {
			continue
		}

		// If this session has requeued lost state from packet loss, merge this
		// tick's stayed changes into the tracker and flush via sendEventualState.
		if tracker.hasDirty() {
			for _, slot := range stayedSlots {
				sh := &slotHot[slot]
				if sh.Gen != tickGen {
					continue
				}
				ch, send := s.compactSlotChangeForSession(sid, sh, &slotOwner[slot])
				if send {
					tracker.markDirtyChange(ch)
				}
			}
			sent, err := s.sendEventualState(sid, tracker, &s.eventualCache)
			if err == nil {
				err = tracker.sendRefreshMarker(&sent)
			}
			total.add(sent)
			if err != nil {
				return err
			}
			continue
		}

		// Pack stayed compact datagrams (including multi-datagram, owner-diff,
		// and fallback frames) directly into slabFrames.
		// A nil index from the steady path means there were no older packets.
		// Do not rescan this tick's completed prefix when resolving the suffix.
		if !steady && len(stayedSlots) != 0 {
			outstanding = s.outstandingMasks(tracker)
		}
		clear(fallbackStreamFrames)
		fallbackStreamFrames = fallbackStreamFrames[:0]
		streamReplicas = replicaStreamBatch{}

		for _, slot := range stayedSlots {
			sh := &slotHot[slot]
			if sh.Gen != tickGen {
				continue
			}
			flags := sh.AuthLenFlags
			pendingMask := outstanding.mask(sh.ID)
			overlap := pendingMask
			if pendingMask&^sh.Mask != 0 {
				overlap = s.movementOverlap(sh.ID, sh.Mask, pendingMask)
			}
			if flags&registry.SlotCompactFallback == 0 && overlap&^sh.Mask == 0 && !tracker.needsStream(sh.ID, sh.Mask) {
				var sf golemnet.SlabFrame
				var ch eventualStateChange
				if flags&registry.SlotCompactHasOwnerDiff == 0 {
					sf = golemnet.SlabFrame{Off: sh.AuthOff, Len: flags & registry.SlotDeltaLenMask}
					ch = eventualStateChange{id: sh.ID, mask: sh.Mask}
				} else if s.sessionOwnsEntity(sid, sh.ID) {
					sf = golemnet.SlabFrame{Off: sh.AuthOff, Len: flags & registry.SlotDeltaLenMask}
					ch = eventualStateChange{id: sh.ID, mask: sh.Mask}
				} else if flags&registry.SlotCompactHasPub != 0 {
					so := &slotOwner[slot]
					sf = golemnet.SlabFrame{Off: so.PubOff, Len: so.PubLen}
					ch = eventualStateChange{id: sh.ID, mask: so.PubMask, public: true}
				} else {
					continue
				}
				if pendingBytes > 0 && pendingBytes+int(sf.Len) > maxDatagramPayload {
					if err := flushDatagram(); err != nil {
						return err
					}
					if disconnected {
						break
					}
				}
				slabFrames = append(slabFrames, sf)
				pendingChanges = append(pendingChanges, ch)
				pendingBytes += int(sf.Len)
				if flags&replicaSlot != 0 {
					compactReplicas.add(int(sf.Len))
				}
				continue
			}

			// Non-direct, oversized or liable to overtake an earlier change.
			ch, send := s.compactSlotChangeForSession(sid, sh, &slotOwner[slot])
			if !send {
				continue
			}
			original := ch.mask
			if !ch.full {
				ch.mask |= overlap
			}
			ch.stream = tracker.needsStream(ch.id, ch.mask)
			if ch.stream && !ch.full {
				ch.mask |= pendingMask
			}
			frame, live, err := s.eventualCache.frame(s, ch)
			if err == nil && live && frame.stream != nil && !ch.full && pendingMask&^ch.mask != 0 {
				ch.mask |= pendingMask
				frame, live, err = s.eventualCache.frame(s, ch)
			}
			if err != nil {
				return err
			}
			if live && frame.ownerScoped && !ch.public && !s.sessionOwnsEntity(sid, ch.id) {
				ch, frame, live, err = s.publicEventualFrame(ch, &s.eventualCache)
				if err != nil {
					return err
				}
			}
			if !live || (frame.datagram == nil && frame.stream == nil) {
				continue
			}
			if !frame.fitsDatagram {
				tracker.streamed(ch)
				if frame.replica != 0 {
					streamReplicas.add(frame.replica, len(frame.stream))
				}
				fallbackStreamFrames = append(fallbackStreamFrames, frame.stream)
				continue
			}
			if pendingBytes > 0 && pendingBytes+frame.payloadLen > maxDatagramPayload {
				if err := flushDatagram(); err != nil {
					return err
				}
				if disconnected {
					break
				}
			}
			start := len(slab.buf)
			slab.buf = golemnet.AppendMovementFrame(slab.buf, frame.datagram, frame.age)
			slabFrames = append(slabFrames, golemnet.SlabFrame{Off: uint32(start), Len: uint32(len(slab.buf) - start)})
			ch.mask &= original // Repeated fields are still tracked by their original token.
			pendingChanges = append(pendingChanges, ch)
			pendingBytes += frame.payloadLen
			if frame.replica != 0 {
				compactReplicas.add(frame.payloadLen)
			}
		}
		if disconnected {
			continue
		}
		if err := flushDatagram(); err != nil {
			return err
		}
		if disconnected {
			continue
		}
		if len(fallbackStreamFrames) > 0 {
			chunks, err := golemnet.ValidateAndCountReliableStreamBatch(entry.Transport, fallbackStreamFrames)
			if err != nil {
				return err
			}
			if err := entry.Session.SendBatchOwnedPrevalidated(fallbackStreamFrames, nil); err != nil {
				if isDisconnectedSessionSend(err) {
					continue
				}
				return err
			}
			streamReplicas.commit(s)
			total.streamBatchedFrames += len(fallbackStreamFrames)
			total.streamWireMsgs += chunks
		}
		if err := tracker.sendRefreshMarker(&total); err != nil {
			return err
		}
	}

	s.finishInterestPass(&result, total, deltasFlushed)
	return nil
}

func (s *Server) compactSlotChangeForSession(sid int64, sh *registry.SlotCompactHot, so *registry.SlotCompactOwner) (eventualStateChange, bool) {
	flags := sh.AuthLenFlags
	if flags&registry.SlotCompactFallback == 0 {
		if flags&registry.SlotCompactHasOwnerDiff == 0 || s.sessionOwnsEntity(sid, sh.ID) {
			return eventualStateChange{id: sh.ID, mask: sh.Mask}, true
		}
		if flags&registry.SlotCompactHasPub != 0 {
			return eventualStateChange{id: sh.ID, mask: so.PubMask, public: true}, true
		}
		return eventualStateChange{}, false
	}
	baseCh := eventualStateChange{id: sh.ID, mask: sh.Mask, full: sh.Mask == 0}
	return s.eventualChangeForSession(sid, baseCh)
}

func (s *Server) streamDeltaForCompactSlot(sid, entityID int64, mask uint64, authCache, publicCache map[int64][]byte) ([]byte, bool, error) {
	e, ok := s.reg.Get(entityID)
	if !ok {
		return nil, false, nil
	}
	if r, ok := e.(*replica); ok {
		data := r.sample.full
		if r.incremental {
			data = r.sample.delta
		}
		return s.streamDeltaForSession(sid, entityID, data, authCache, publicCache)
	}
	view := s.viewForSession(sid, e)
	if view == authoritativeView {
		if wrapped, hit := authCache[entityID]; hit {
			return wrapped, wrapped != nil, nil
		}
		var raw []byte
		var err error
		if d, ok := e.(registry.ReplicationDeltaEntity); ok && mask != 0 {
			raw, err = registry.MovementDelta(e, d, mask)
		} else {
			raw, err = registry.ReplicationFull(e, false)
		}
		if err != nil {
			return nil, false, err
		}
		if raw == nil {
			authCache[entityID] = nil
			return nil, false, nil
		}
		wrapped := s.listener.Wrap(raw)
		authCache[entityID] = wrapped
		return wrapped, true, nil
	}
	if wrapped, hit := publicCache[entityID]; hit {
		return wrapped, wrapped != nil, nil
	}
	scoped := e.(registry.OwnerScopedEntity)
	var raw []byte
	var err error
	if d, ok := e.(registry.ReplicationDeltaEntity); ok && mask != 0 {
		pubMask := scoped.PublicReplicationMask(mask)
		if pubMask == 0 {
			publicCache[entityID] = nil
			return nil, false, nil
		}
		raw, err = registry.MovementDelta(e, d, pubMask)
	} else {
		raw, err = registry.ReplicationFull(e, true)
	}
	if err != nil {
		return nil, false, err
	}
	if raw == nil {
		publicCache[entityID] = nil
		return nil, false, nil
	}
	wrapped := s.listener.Wrap(raw)
	publicCache[entityID] = wrapped
	return wrapped, true, nil
}

// deliverInterestArenaTick flushes dirty entities into a refcounted contiguous
// slab and delivers single-space diffs from s.diffArena with zero steady-state
// heap allocations on both reliable stream and eventual datagram lanes.
func (s *Server) deliverInterestArenaTick(ownershipPending map[int64]ownershipRefresh, resyncs map[int64]map[int64]struct{}, diff *workerDiffPass) error {
	defer s.diffArena.Reset()
	if diff != nil {
		defer diff.ready.Wait() // also protect the arena if a custom encoder panics
	}
	useDatagrams := s.usesDatagramStateUpdates()
	// A WebSocket can join after the diff. If it contains only slots, stay
	// on the compact path, which also handles late stream recipients. The
	// ordinary path requires Stayed IDs for every existing recipient.
	if useDatagrams && s.onUpdates == nil && (!s.diffArena.NeedStayedIDs || !s.listener.HasWebSocketSessions()) {
		return s.deliverInterestDatagramArenaTick(ownershipPending, resyncs, diff.takeArrivals())
	}
	canPoolSlab := s.onUpdates == nil && !useDatagrams
	var slab *tickSlab
	if canPoolSlab {
		slab = s.acquireTickSlab()
		defer slab.Release()
	} else {
		slab = &tickSlab{buf: make([]byte, 0, 64*1024)}
	}

	defaultWrap := s.listener.UsesDefaultEntityWrapper()
	wrapField := 0
	if defaultWrap {
		wrapField = serverMessageEntityField
	}
	populateDeltas := s.onUpdates != nil || useDatagrams || s.hasReplicationObservers()

	var (
		slotCap   int
		tickGen   uint32
		slotHot   []registry.SlotDeltaHot
		slotOwner []registry.SlotDeltaOwner
	)
	directSlots := defaultWrap && !useDatagrams
	if directSlots {
		if diff != nil {
			// Only the diff helper may read the manager before the join.
			slotCap = diff.slots
		} else {
			slotCap = s.interest.SlotCapacity()
		}
		tickGen, slotHot, slotOwner = s.prepareDeltaSlots(slotCap)
	}

	var (
		deltasFlushed int
		err           error
	)
	slab.buf, s.flushedMeta, deltasFlushed, err = s.reg.FlushAllWrappedInto(
		&s.flushResult, slab.buf, wrapField, populateDeltas,
		slotHot, slotOwner, s.flushedMeta[:0],
	)
	arrivals := diff.takeArrivals()
	if err != nil {
		s.flushResult.Reset()
		s.flushedMeta = s.flushedMeta[:0]
		return err
	}
	scratch := &s.replicationScratch
	scratch.init()
	// Registered after slab.Release() so observers run before the slab is released.
	defer func() {
		clear(s.sessionEntries)
		s.sessionEntries = s.sessionEntries[:0]
		scratch.reset()
		if populateDeltas {
			s.publishReplicationFrame(s.flushResult)
		}
		s.flushResult.Reset()
		s.flushedMeta = s.flushedMeta[:0]
	}()

	result := s.flushResult

	hasSpawns := len(result.SpawnIDs) > 0
	if hasSpawns {
		for i, id := range result.SpawnIDs {
			data := result.Spawns[i]
			scratch.spawnData[id] = data
			scratch.wrappedFull[id] = s.listener.Wrap(data)
		}
	}

	if len(result.Removals) > 0 {
		var removalSlab *tickSlab
		if defaultWrap {
			removalSlab = slab
		}
		if err := s.prepareRemovals(&result, removalSlab); err != nil {
			return err
		}
	}

	s.publishFilteredUpdates(result)

	if useDatagrams {
		ownerScopedDeltas := false
		for i, id := range result.DeltaIDs {
			scratch.deltaData[id] = result.Deltas[i]
			if s.flushedMeta[i].OwnerScoped {
				ownerScopedDeltas = true
			}
			scratch.eventualChanges[id] = s.eventualChangeForDelta(id)
		}
		s.eventualCache.reset()
		tick := &replicationTick{
			replicationScratch: scratch,
			ownerScopedDeltas:  ownerScopedDeltas,
			eventualCache:      &s.eventualCache,
			entityResyncs:      resyncs,
		}
		entries := s.appendSessions(s.sessionEntries[:0])
		s.sessionEntries = entries
		hasWT := false
		for i := range entries {
			if entries[i].Transport == golemnet.TransportWebTransport {
				hasWT = true
				break
			}
		}
		if hasWT && !ownerScopedDeltas {
			for id, ch := range tick.eventualChanges {
				frame, err := s.eventualPreparedFrameForChange(ch)
				if err != nil {
					return err
				}
				tick.eventualFrames[id] = frame
			}
		}
		var total eventualStateSendStats
		arena := &s.diffArena
		sessions := arena.Sessions
		si := 0
		for i := range entries {
			sid := entries[i].ID
			for si < len(sessions) && sessions[si].SessionID < sid {
				si++
			}
			if si >= len(sessions) || sessions[si].SessionID != sid {
				continue
			}
			span := &sessions[si]
			si++
			diff := interest.Diff{
				Entered: arena.Entered[span.EnterStart:span.EnterEnd],
				Stayed:  arena.Stayed[span.StayStart:span.StayEnd],
				Exited:  arena.Exited[span.ExitStart:span.ExitEnd],
			}
			s.stageMovementDiff(sid, diff.Exited, result.MovementResets, diff.Stayed, nil)
			plan := sessionSpacePlan{orphanRevisions: arrivals[sid]}
			sent, disconnected, err := s.deliverReplicationDiff(sid, entries[i].Transport, diff, tick, ownershipPending, replicationFOI, plan)
			total.add(sent)
			if err != nil {
				return err
			}
			if disconnected {
				continue
			}
		}
		s.finishInterestPass(&result, total, deltasFlushed)
		return nil
	}

	// Stream-lane fast path: index any remaining flushed deltas into dense slot
	// tables so delivery avoids hash maps, registry locks, and redundant marshaling.
	if !directSlots {
		slotCap = s.interest.SlotCapacity()
		tickGen, slotHot, slotOwner = s.prepareDeltaSlots(slotCap)
	}
	slabBuf := slab.buf
	if !defaultWrap {
		// Custom wrapper installed (tests): wrap each flushed delta once.
		for i := range s.flushedMeta {
			dm := &s.flushedMeta[i]
			authWrapped := s.listener.Wrap(slabBuf[dm.AuthOff : dm.AuthOff+dm.AuthLen])
			scratch.wrappedDeltas[dm.ID] = authWrapped
			if dm.HasOwnerDiff && dm.HasPub {
				scratch.wrappedPublicDelta[dm.ID] = s.listener.Wrap(slabBuf[dm.PubOff : dm.PubOff+dm.PubLen])
			} else if !dm.HasOwnerDiff {
				scratch.wrappedPublicDelta[dm.ID] = authWrapped
			}
		}
	}
	for i := range s.flushedMeta {
		dm := &s.flushedMeta[i]
		slot := dm.InterestSlot
		if uint(slot) >= uint(slotCap) {
			var ok bool
			slot, ok = s.interest.LookupSlot(dm.ID)
			if !ok {
				continue
			}
		}
		slotHot[slot] = registry.SlotDeltaHot{
			AuthOff:      dm.AuthOff,
			AuthLenFlags: registry.PackSlotDeltaFlags(dm.AuthLen, dm.HasOwnerDiff, dm.HasPub),
		}
		if dm.HasOwnerDiff || !defaultWrap {
			slotOwner[slot] = registry.SlotDeltaOwner{
				ID:     dm.ID,
				PubOff: dm.PubOff,
				PubLen: dm.PubLen,
			}
		}
	}
	// Mark retained slots requiring a full refresh. Other recipients
	// can still use the single-chunk path.
	replicaReasons := s.markReplicaStreamSlots()
	hasStayedSpawns := false
	if hasSpawns {
		spawnGen := s.spawnGen
		for _, id := range result.SpawnIDs {
			if slot, ok := s.interest.LookupSlot(id); ok {
				if !s.interest.IsFreshThisTick(slot) {
					spawnGen[slot] = tickGen
					slotHot[slot].AuthLenFlags |= refreshedSlot
					hasStayedSpawns = true
				}
			}
		}
	}

	entries := s.appendSessions(s.sessionEntries[:0])
	s.sessionEntries = entries

	tick := &replicationTick{replicationScratch: scratch}
	if defaultWrap && canPoolSlab {
		tick.slab = slab
	}
	arena := &s.diffArena
	sessions := arena.Sessions
	hasOwnership := len(ownershipPending) > 0
	var localWakes golemnet.StreamWakes
	wakes := &localWakes
	if s.Partitioned() {
		wakes = &s.worker.streamWakes
	} else {
		defer localWakes.Flush()
	}
	var pass *workerStreamPass
	if s.Partitioned() && canPoolSlab && defaultWrap && !populateDeltas &&
		len(entries) >= 256 && s.reg.AllDirectReporters() {
		pass = &s.worker.streamPass
		pass.checkStamp = s.config.SendServerTicks
	}
	checkStamp := s.config.SendServerTicks
	spawnGen := s.spawnGen
	var total eventualStateSendStats
	streamFrames := scratch.streamFrames[:0]
	slabFrames := slab.frames[:0]
	defer func() {
		clear(streamFrames)
		scratch.streamFrames = streamFrames[:0]
		slab.frames = slabFrames
	}()
	si := 0

	// Pre-retain one slab reference per session entry up front so we avoid
	// 1,000 contended atomic Retain() calls competing with writePump Releases.
	preRetained := int32(0)
	retainedUsed := int32(0)
	if canPoolSlab && len(entries) > 0 {
		preRetained = int32(len(entries))
		slab.RetainN(preRetained)
		defer func() {
			if unused := preRetained - retainedUsed; unused > 0 {
				slab.ReleaseN(unused)
			}
		}()
	}

	for i := range entries {
		entry := &entries[i]
		sid := entry.ID
		for si < len(sessions) && sessions[si].SessionID < sid {
			si++
		}
		if si >= len(sessions) || sessions[si].SessionID != sid {
			continue
		}
		span := &sessions[si]
		si++

		stayedSlots := span.StayedDirect
		if stayedSlots == nil && span.StayStart < span.StayEnd {
			stayedSlots = arena.StayedSlots[span.StayStart:span.StayEnd]
		}
		if span.ExitStart != span.ExitEnd || len(result.MovementResets) != 0 {
			s.stageMovementDiff(sid, arena.Exited[span.ExitStart:span.ExitEnd], result.MovementResets, nil, stayedSlots)
		}

		// Zero-copy pointer-free SlabFrame fast path for steady-state sessions
		// with only stayed updates.
		if defaultWrap && span.EnterStart == span.EnterEnd && span.ExitStart == span.ExitEnd && !hasOwnership {
			if len(stayedSlots) == 0 {
				continue
			}
			fStart := len(slabFrames)
			// A conservative size bound proves the entire batch fits one write.
			// The top bits redirect owner-only or mixed deltas to the general
			// recipient-aware path, as do spawns and larger batches.
			if maxSize := golemnet.SingleChunkFrameBudget(len(stayedSlots)); maxSize > 0 {
				if cap(slabFrames)-fStart < len(stayedSlots) {
					slabFrames = slices.Grow(slabFrames, len(stayedSlots))
				}
				dst := slabFrames[fStart : fStart+len(stayedSlots)]
				nFrames := 0
				var replicas replicaStreamChunk
				for _, slot := range stayedSlots {
					sh := slotHot[slot]
					size := sh.AuthLenFlags &^ replicaSlot
					if size > maxSize {
						nFrames = -1
						break
					}
					if size != 0 {
						if sh.AuthLenFlags&replicaSlot != 0 {
							replicas.add(replicaReasons[slot], size)
						}
						dst[nFrames] = golemnet.SlabFrame{Off: sh.AuthOff, Len: size}
						nFrames++
					}
				}
				if nFrames == 0 {
					continue
				}
				if nFrames > 0 {
					slabFrames = slabFrames[:fStart+nFrames]
					var owner golemnet.Releaser
					if canPoolSlab {
						retainedUsed++
						owner = slab
					}
					if pass != nil {
						pass.add(slab, entry.Session, fStart, len(slabFrames)).replicas = replicas
						continue
					}
					batch := slabFrames[fStart:len(slabFrames)]
					if err := wakes.SendSlabBatchPrevalidated(entry.Session, slabBuf, batch, owner, checkStamp); err != nil {
						if isDisconnectedSessionSend(err) {
							continue
						}
						return err
					}
					if replicas.deltaBytes != 0 || replicas.fullBytes != 0 {
						var accepted replicaStreamBatch
						accepted.addChunk(&replicas)
						accepted.commit(s)
					}
					total.streamBatchedFrames += nFrames
					total.streamWireMsgs++
					continue
				}
			}
		}

		clear(streamFrames)
		streamFrames = streamFrames[:0]
		var streamReplicas replicaStreamBatch

		if span.EnterStart < span.EnterEnd {
			for _, id := range arena.Entered[span.EnterStart:span.EnterEnd] {
				_, retained := arrivals[sid][id]
				data, ok, err := s.movementFull(sid, id, scratch.spawnData, scratch.wrappedFull, scratch.wrappedPublicFull, tick.slab, retained)
				if err != nil {
					return fmt.Errorf("full update for entity %d entering %s: %w", id, replicationFOI, err)
				}
				if ok {
					streamFrames = append(streamFrames, data)
					streamReplicas.record(s, id, replicaInitial, len(data))
				}
			}
		}

		if len(stayedSlots) > 0 {
			for _, slot := range stayedSlots {
				sh := &slotHot[slot]
				if flags := sh.AuthLenFlags &^ (refreshedSlot | replicaSlot); flags != 0 {
					before := len(streamFrames)
					if defaultWrap {
						if flags&registry.SlotDeltaHasOwnerDiff == 0 {
							fLen := flags & registry.SlotDeltaLenMask
							streamFrames = append(streamFrames, slabBuf[sh.AuthOff:sh.AuthOff+fLen])
						} else {
							so := &slotOwner[slot]
							if s.sessionOwnsEntity(sid, so.ID) {
								fLen := flags & registry.SlotDeltaLenMask
								streamFrames = append(streamFrames, slabBuf[sh.AuthOff:sh.AuthOff+fLen])
							} else if flags&registry.SlotDeltaHasPub != 0 {
								streamFrames = append(streamFrames, slabBuf[so.PubOff:so.PubOff+so.PubLen])
							}
						}
					} else {
						so := &slotOwner[slot]
						if flags&registry.SlotDeltaHasOwnerDiff == 0 || s.sessionOwnsEntity(sid, so.ID) {
							streamFrames = append(streamFrames, scratch.wrappedDeltas[so.ID])
						} else if flags&registry.SlotDeltaHasPub != 0 {
							streamFrames = append(streamFrames, scratch.wrappedPublicDelta[so.ID])
						}
					}
					if sh.AuthLenFlags&replicaSlot != 0 && len(streamFrames) > before {
						size := len(streamFrames[before])
						streamReplicas.add(replicaReasons[slot], size)
					}
				}
				if hasStayedSpawns && spawnGen[slot] == tickGen {
					for _, id := range result.SpawnIDs {
						if sSlot, ok := s.interest.LookupSlot(id); ok && sSlot == slot {
							data, ok, err := s.movementFull(sid, id, scratch.spawnData, scratch.wrappedFull, scratch.wrappedPublicFull, tick.slab, true)
							if err != nil {
								return err
							}
							if ok {
								streamFrames = append(streamFrames, data)
								streamReplicas.record(s, id, replicaAuthority, len(data))
							}
							break
						}
					}
				}
			}
		}

		if span.ExitStart < span.ExitEnd {
			for _, id := range arena.Exited[span.ExitStart:span.ExitEnd] {
				data, err := s.wrappedExitWithFallback(tick, id, replicationFOI, arrivals[sid])
				if err != nil {
					return err
				}
				streamFrames = append(streamFrames, data)
			}
		}

		if hasOwnership {
			var err error
			streamFrames, err = s.appendOwnershipRefreshFrames(sid, ownershipPending, arena.Stayed[span.StayStart:span.StayEnd], scratch.wrappedFull, scratch.wrappedPublicFull, streamFrames)
			if err != nil {
				return err
			}
		}

		if len(streamFrames) > 0 {
			chunks, err := golemnet.ValidateAndCountReliableStreamBatch(entry.Transport, streamFrames)
			if err != nil {
				return err
			}
			var owner golemnet.Releaser
			if canPoolSlab {
				retainedUsed++
				owner = slab
			}
			if err := wakes.SendBatchOwnedPrevalidated(entry.Session, streamFrames, owner); err != nil {
				if isDisconnectedSessionSend(err) {
					continue
				}
				return err
			}
			if span.EnterStart < span.EnterEnd {
				s.audienceSpawnsQueued(sid)
			}
			streamReplicas.commit(s)
			total.streamBatchedFrames += len(streamFrames)
			total.streamWireMsgs += chunks
		}
	}

	if pass != nil && len(pass.jobs) != 0 {
		s.recordOrphanRemovals(&result)
		s.cleanupVisibilityForRemovals(result.Removals)
		pass.stats, pass.flushed = total, deltasFlushed
	} else {
		s.finishInterestPass(&result, total, deltasFlushed)
	}
	return nil
}

func (s *Server) usesDatagramStateUpdates() bool {
	return s.config.StateUpdateLane == StateUpdateLaneDatagram
}

func (s *Server) hasDatagramStateSessions(sessionIDs []int64) bool {
	if !s.usesDatagramStateUpdates() {
		return false
	}
	for _, sessionID := range sessionIDs {
		if transport, ok := s.listener.SessionTransport(sessionID); ok && transport == golemnet.TransportWebTransport {
			return true
		}
	}
	return false
}

// isDisconnectedSessionSend reports whether an automatic replication send lost
// its target session after taking a connected-session snapshot.
func isDisconnectedSessionSend(err error) bool {
	return errors.Is(err, golemnet.ErrSessionNotFound)
}

// storeReplicationSnapshot records counts for the most recently completed
// flush/broadcast (tick goroutine only). Wire message totals include every
// session (broadcast multiplies by client count; interest sums per-send chunks).
// Always stored so game hosts can expose metrics without enabling 1 Hz logging.
func (s *Server) storeReplicationSnapshot(streamBatched, streamWireMsgs, datagramBatched, datagramWireMsgs, deltasFlushed int) {
	s.replStatsMu.Lock()
	defer s.replStatsMu.Unlock()
	s.replLastTick = s.tick
	s.replDeltasFlushed = deltasFlushed
	s.replStreamBatched = streamBatched
	s.replStreamMsgs = streamWireMsgs
	s.replDatagramBatched = datagramBatched
	s.replDatagramMsgs = datagramWireMsgs
}

func (s *Server) logReplicationStatsLine() {
	r := s.ReplicationStats()
	log.Printf("golem: replication last_tick=%d flushed_entity_deltas=%d stream{batched_frames=%d wire_msgs=%d} datagram{batched_frames=%d wire_payloads=%d}",
		r.LastTick, r.DeltasFlushed, r.StreamBatchedFrames, r.StreamWireMsgs, r.DatagramBatchedFrames, r.DatagramWirePayloads)
	log.Printf("golem: net outbound backlog %s", s.listener.OutboundBacklogForLog(time.Now()))
}

func (s *Server) replicationStatsLoop(ctx context.Context) {
	// Ticker's first fire is one period later; emit once immediately so
	// logging is visible without waiting and before the first game tick
	// (values may be zero until a tick runs).
	s.logReplicationStatsLine()
	period := time.NewTicker(time.Second)
	defer period.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-period.C:
			s.logReplicationStatsLine()
		}
	}
}
