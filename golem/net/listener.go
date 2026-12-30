package net

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/quic-go"
	"github.com/demiurgos-hub/quic-go/http3"
	"github.com/demiurgos-hub/webtransport-go"
)

// Listener manages client sessions and bridges the game-loop deltas to the
// configured primary transport plus any explicitly mounted fallback handler.
type Listener struct {
	writers  []writeGroup
	registry *registry.Registry
	config   Config

	mu              sync.RWMutex
	sessions        map[int64]*Session
	sortedSessions  []SessionEntry // cached sorted snapshot updated in addSession/removeSession
	sortedIDs       []int64        // cached sorted session IDs updated in addSession/removeSession
	pendingSessions map[*Session]struct{}
	// tickStamp is the frame that leads each session's first stream message
	// of a tick (SetTickStamp); nil when stamping is off.
	tickStamp       listenerTickStamps
	closing         bool
	sessionHandlers sync.WaitGroup
	nextID          atomic.Int64
	wsSessions      atomic.Int32

	interestEnabled         bool // when true, skip entity snapshot on connect (interest system handles it)
	onUpgrade               func(*http.Request) (any, error)
	onUpgradeAbandoned      func(data any)
	admitSession            func() (release func(), ok bool)
	onConnect               func(*Session)
	onMessage               func(*Session, []byte)
	onDatagram              func(*Session, []byte)
	onReliableUnordered     func(*Session, []byte)
	onReliableOrdered       func(*Session, []byte)
	onEventualStateFeedback func(*Session, []EventualStateDelivery)
	onSpaceAck              func(*Session, uint64)
	onEntityResync          func(*Session, int64)
	onDisconnect            func(*Session)
	messageWrapper          func([]byte) []byte      // wraps outgoing entity frames (ServerMessage tag 1)
	defaultEntityWrapper    bool                     // true when messageWrapper is the standard WrapEntityUpdate
	worldSnapshotFunc       func() ([][]byte, error) // returns fully-wrapped ServerMessage bytes for world data
	entitySnapshotFunc      func(sessionID int64) ([]EntitySnapshot, error)
	entitySnapshotComplete  func(sessionID int64, entityIDs []int64)

	wtServer      *webtransport.Server
	wtCheckOrigin func(*http.Request) bool
	// wsCheckOrigin is the WebSocket origin policy; wsCheckOriginCustom is
	// true when it was installed by SetWebSocketCheckOrigin.
	wsCheckOrigin       func(*http.Request) bool
	wsCheckOriginCustom bool
	readyOnce           sync.Once
	readyCh             chan struct{}
	readyErr            error

	// tlsCertificate is the certificate served by the integrated WebTransport
	// listener. tlsReloadMu serializes reloads and guards tlsFileStamps, the
	// file stamps observed for the last successful load.
	tlsCertificate certificateHolder
	tlsReloadMu    sync.Mutex
	tlsFileStamps  certificateFileStamps
	// boundAddr records the integrated listener's bound local address (string).
	boundAddr    atomic.Value
	udpTransport atomic.Pointer[quic.Transport]

	// Deltas for OutboundBacklogForLog: previous cumulative wire counters per session.
	outboundLogMu sync.Mutex
	trafficPrev   map[int64]trafficCounters
}

const webTransportAcceptStreamTimeout = 10 * time.Second

// NewListener creates a Listener bound to the given registry and config.
func NewListener(reg *registry.Registry, cfg Config) *Listener {
	cfg.Transport = normalizeTransport(cfg.Transport)
	if cfg.Path == "" {
		if cfg.Transport == TransportWebTransport {
			cfg.Path = "/wt"
		} else {
			cfg.Path = "/ws"
		}
	}
	return &Listener{
		writers:         newWriteGroups(),
		registry:        reg,
		config:          cfg,
		sessions:        make(map[int64]*Session),
		trafficPrev:     make(map[int64]trafficCounters),
		pendingSessions: make(map[*Session]struct{}),
		wtCheckOrigin:   newWebTransportCheckOrigin(cfg),
		wsCheckOrigin:   newWebSocketCheckOrigin(cfg),
		readyCh:         make(chan struct{}),
	}
}

// WaitReady blocks until the listener has prepared its transport endpoint.
// For WebTransport, readiness means the TLS certificate has been resolved and
// any certificate hashes have been computed.
func (l *Listener) WaitReady(ctx context.Context) error {
	select {
	case <-l.readyCh:
		return l.readyErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Listener) signalReady(err error) {
	l.readyOnce.Do(func() {
		l.readyErr = err
		close(l.readyCh)
	})
}

// Handler returns the configured primary transport endpoint handler for
// external mounting on a custom router. When using WebTransport, pair it with
// WebTransportServer on a caller-owned HTTP/3 server.
func (l *Listener) Handler() http.HandlerFunc {
	if l.config.Transport == TransportWebTransport {
		l.WebTransportServer(nil)
		return l.handleWebTransport
	}
	return l.handleWS
}

// WebSocketHandler returns a WebSocket endpoint handler backed by the same
// session registry and hooks as Handler. It is available regardless of the
// configured primary transport so WebTransport servers can expose a fallback
// endpoint on a caller-owned HTTP server.
func (l *Listener) WebSocketHandler() http.HandlerFunc {
	return l.handleWS
}

// OnUpgrade registers a hook called before transport session acceptance. The
// hook receives the HTTP request for auth inspection (headers, query params,
// cookies). Returning a non-nil error rejects the request with HTTP 401;
// otherwise the returned value is stored in Session.Data before OnConnect.
// An accepted upgrade that never becomes a session is reported to
// OnUpgradeAbandoned instead.
func (l *Listener) OnUpgrade(fn func(*http.Request) (any, error)) { l.onUpgrade = fn }

// OnUpgradeAbandoned registers a hook for upgrades that OnUpgrade accepted
// but that never became a session: the transport upgrade or stream accept
// failed, the initial snapshot could not be sent, or the listener began
// closing first. It receives the data OnUpgrade returned. Every request for
// which OnUpgrade returned a nil error ends in exactly one of OnConnect
// (followed later by OnDisconnect) or this hook. It runs on the request's
// handler goroutine before that handler returns, so CloseSessions returns
// only after every such call. Call it before serving.
func (l *Listener) OnUpgradeAbandoned(fn func(data any)) { l.onUpgradeAbandoned = fn }

// SetSessionAdmission installs admit, which every session request that passed
// the origin check must pass before OnUpgrade runs; returning false refuses
// the request with HTTP 503. When admit returns true, exactly one party
// later calls release: the listener, when the request ends with no hook
// to report it (OnUpgrade refused it, or it failed before OnConnect while
// OnUpgrade or OnUpgradeAbandoned is unset); otherwise the owner of
// OnUpgradeAbandoned for an abandoned upgrade, or of OnConnect and
// OnDisconnect for a session, once it has handled the terminal event. Call it
// before serving.
func (l *Listener) SetSessionAdmission(admit func() (release func(), ok bool)) {
	l.admitSession = admit
}

// SetWebTransportCheckOrigin overrides the WebTransport origin policy.
// Rejected requests receive HTTP 403 before OnUpgrade runs. Passing nil
// restores the policy built from Config.
func (l *Listener) SetWebTransportCheckOrigin(fn func(*http.Request) bool) {
	l.wtCheckOrigin = fn
	if l.wtCheckOrigin == nil {
		l.wtCheckOrigin = newWebTransportCheckOrigin(l.config)
	}
}

// webTransportOriginKey marks a request whose origin handleWebTransport has
// already allowed, so Upgrade does not ask the policy a second time.
type webTransportOriginKey struct{}

// upgradeCheckOrigin is the WebTransport server's CheckOrigin: it reuses the
// decision handleWebTransport made before OnUpgrade, and asks the policy only
// for requests that did not come through it (a caller-owned route using
// WebTransportServer directly).
func (l *Listener) upgradeCheckOrigin(r *http.Request) bool {
	if allowed, ok := r.Context().Value(webTransportOriginKey{}).(bool); ok {
		return allowed
	}
	return l.wtCheckOrigin(r)
}

// SetWebSocketCheckOrigin overrides the WebSocket origin policy used by
// Handler and WebSocketHandler. fn returns true to accept the upgrade request;
// rejected requests receive HTTP 403 before the upgrade and before OnUpgrade
// runs. Passing nil restores the policy built from Config: requests without an
// Origin header, same-origin requests, origins listed in
// WebTransportAllowedOrigins, same-hostname origins when
// WebTransportAllowSameHostOrigin is set, and loopback-to-loopback requests are
// accepted. Install a function that always returns true to accept any origin.
// Call it before the listener starts serving.
func (l *Listener) SetWebSocketCheckOrigin(fn func(*http.Request) bool) {
	if fn == nil {
		l.wsCheckOrigin = newWebSocketCheckOrigin(l.config)
		l.wsCheckOriginCustom = false
		return
	}
	l.wsCheckOrigin = fn
	l.wsCheckOriginCustom = true
}

// OnConnect registers a hook called after a new client receives
// the world-state snapshot and is fully connected.
func (l *Listener) OnConnect(fn func(*Session)) { l.onConnect = fn }

// OnMessage registers a hook called when a client sends a binary message.
func (l *Listener) OnMessage(fn func(*Session, []byte)) { l.onMessage = fn }

// OnDatagram registers a hook called when a client sends a raw unreliable datagram.
func (l *Listener) OnDatagram(fn func(*Session, []byte)) { l.onDatagram = fn }

// OnReliableUnordered registers a hook called when a client sends a reliable unordered datagram.
func (l *Listener) OnReliableUnordered(fn func(*Session, []byte)) { l.onReliableUnordered = fn }

// OnReliableOrdered registers a hook called when a client sends a reliable ordered datagram.
func (l *Listener) OnReliableOrdered(fn func(*Session, []byte)) { l.onReliableOrdered = fn }

// OnEventualStateFeedback registers a hook called when eventual state datagrams are ACKed or lost.
// The callback may retain its feedback slice.
func (l *Listener) OnEventualStateFeedback(fn func(*Session, []EventualStateDelivery)) {
	if fn == nil {
		l.onEventualStateFeedback = nil
		return
	}
	l.onEventualStateFeedback = func(s *Session, feedback []EventualStateDelivery) {
		fn(s, append([]EventualStateDelivery(nil), feedback...))
	}
}

// OnBorrowedEventualStateFeedback replaces the feedback hook with one that
// consumes a borrowed slice. Copy any entries needed after the callback returns.
func (l *Listener) OnBorrowedEventualStateFeedback(fn func(*Session, []EventualStateDelivery)) {
	l.onEventualStateFeedback = fn
}

// OnSpaceAck registers a hook called with the transition counter when a client
// acknowledges a space transition with the SpaceAck control frame
// (netwire.SpaceAckControlPrefix plus a big-endian uint64). The frame is
// consumed by the session and never reaches OnMessage.
func (l *Listener) OnSpaceAck(fn func(*Session, uint64)) { l.onSpaceAck = fn }

// OnEntityResync registers a hook called with the entity ID when a client
// requests a full state of one entity with the EntityResync control frame
// (netwire.EntityResyncControlPrefix plus a big-endian uint64). Clients send
// it after evicting compact datagram records held for an entity whose spawn
// had not arrived yet. The frame is consumed by the session and never reaches
// OnMessage.
func (l *Listener) OnEntityResync(fn func(*Session, int64)) { l.onEntityResync = fn }

// OnDisconnect registers a hook called when a client disconnects.
func (l *Listener) OnDisconnect(fn func(*Session)) { l.onDisconnect = fn }

// SetMessageWrapper registers a function that wraps every outgoing entity
// frame (broadcasts and snapshots). World frames bypass this wrapper entirely.
func (l *Listener) SetMessageWrapper(fn func([]byte) []byte) {
	l.messageWrapper = fn
	l.defaultEntityWrapper = false
}

// SetDefaultEntityWrapper registers the standard ServerMessage field-1 wrapper
// so the runtime can use zero-copy inline slab framing while still honoring
// any custom wrapper later installed via SetMessageWrapper.
func (l *Listener) SetDefaultEntityWrapper(fn func([]byte) []byte) {
	l.messageWrapper = fn
	l.defaultEntityWrapper = true
}

// UsesDefaultEntityWrapper reports whether the active message wrapper is the
// standard ServerMessage field-1 entity wrapper.
func (l *Listener) UsesDefaultEntityWrapper() bool {
	return l.defaultEntityWrapper
}

// SetWorldSnapshotFunc registers a closure that returns fully-wrapped
// ServerMessage bytes for all world data. Called during sendSnapshot to
// deliver world state before entity snapshots on connect.
func (l *Listener) SetWorldSnapshotFunc(fn func() ([][]byte, error)) { l.worldSnapshotFunc = fn }

// EntitySnapshot is one entity FullUpdate frame for a connect-time snapshot,
// paired with its entity ID so callers can track per-session known state.
type EntitySnapshot struct {
	EntityID int64
	Data     []byte // unwrapped entity FullUpdate bytes
}

// SetEntitySnapshotFunc registers a session-aware entity snapshot provider.
// When nil (the default), sendSnapshot uses registry.SnapshotAll() for
// low-level Listener users. When set, results must preserve entity IDs so
// known-state bookkeeping can match delivered frames.
func (l *Listener) SetEntitySnapshotFunc(fn func(sessionID int64) ([]EntitySnapshot, error)) {
	l.entitySnapshotFunc = fn
}

// SetEntitySnapshotCompleteFunc registers a callback invoked with the entity
// IDs that were successfully written during sendSnapshot. It runs only after
// every entity snapshot frame succeeds; partial failures close the connection
// without calling this hook, so known state must not be committed earlier.
func (l *Listener) SetEntitySnapshotCompleteFunc(fn func(sessionID int64, entityIDs []int64)) {
	l.entitySnapshotComplete = fn
}

// CertificateHashes returns the SHA-256 hashes of the certificate chain the
// integrated WebTransport listener is currently serving, or nil before the
// certificate is loaded. After ReloadCertificate succeeds it reports the new
// certificate. The result is a deep copy and safe for concurrent use.
func (l *Listener) CertificateHashes() []CertificateHash {
	return l.tlsCertificate.hashes()
}

// BroadcastRaw sends a single pre-wrapped frame to every connected session.
// Does NOT apply messageWrapper — callers are responsible for framing.
func (l *Listener) BroadcastRaw(data []byte) error {
	if err := validateReliableMessageSize(data); err != nil {
		return err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, s := range l.sessions {
		s.Send(data)
	}
	return nil
}

// SendRawTo sends a single pre-wrapped frame to each listed session that is
// still connected; sessions that are gone are skipped. Like BroadcastRaw it
// does NOT apply messageWrapper and validates the frame size first.
func (l *Listener) SendRawTo(sessionIDs []int64, data []byte) error {
	if err := validateReliableMessageSize(data); err != nil {
		return err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, id := range sessionIDs {
		if s, ok := l.sessions[id]; ok {
			s.Send(data)
		}
	}
	return nil
}

// Broadcast sends a set of serialized entity messages to every connected
// session in a single queued batch.
func (l *Listener) Broadcast(deltas [][]byte) error {
	return l.BroadcastBatch(deltas)
}

// Send delivers a single binary message to a specific session without
// altering bytes. When a messageWrapper is set, Broadcast and snapshots wrap
// entity frames automatically; Send does not—callers must supply fully
// framed wire bytes if clients expect a ServerMessage envelope.
func (l *Listener) Send(sessionID int64, data []byte) error {
	if err := validateReliableMessageSize(data); err != nil {
		return err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s, ok := l.sessions[sessionID]
	if !ok {
		return fmt.Errorf("%w: %d", ErrSessionNotFound, sessionID)
	}
	s.Send(data)
	return nil
}

// SetInterestEnabled toggles interest-managed mode. When enabled, the entity
// snapshot on connect is skipped (the interest system sends initial visibility
// on the first tick after FOI assignment). World data is still sent.
func (l *Listener) SetInterestEnabled(v bool) { l.interestEnabled = v }

// SessionEntry is a connected session snapshot entry ordered by Session ID.
type SessionEntry struct {
	ID        int64
	Session   *Session
	Transport Transport
}

// SessionIDs returns a snapshot of all currently connected session IDs in
// ascending order.
func (l *Listener) SessionIDs() []int64 {
	l.mu.RLock()
	ids := make([]int64, len(l.sortedIDs))
	copy(ids, l.sortedIDs)
	l.mu.RUnlock()
	return ids
}

// AppendSessionEntries appends connected session snapshots in ascending ID
// order to dst and returns the extended slice. Callers may reuse dst across
// ticks to avoid per-tick allocations and per-session lock lookups.
func (l *Listener) AppendSessionEntries(dst []SessionEntry) []SessionEntry {
	l.mu.RLock()
	dst = append(dst, l.sortedSessions...)
	l.mu.RUnlock()
	return dst
}

// FilterConnectedSessions filters ids in-place under a single read lock,
// keeping only session IDs that are currently connected.
func (l *Listener) FilterConnectedSessions(ids []int64) []int64 {
	if len(ids) == 0 {
		return ids
	}
	l.mu.RLock()
	out := ids[:0]
	for _, id := range ids {
		if _, ok := l.sessions[id]; ok {
			out = append(out, id)
		}
	}
	l.mu.RUnlock()
	return out
}

// HasWebSocketSessions reports whether any currently connected session uses a
// non-WebTransport (e.g. WebSocket) transport. Lock-free.
func (l *Listener) HasWebSocketSessions() bool {
	return l.wsSessions.Load() > 0
}

// SessionActive reports whether a registered connection is still open for gameplay.
func (l *Listener) SessionActive(id int64) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sessions[id]
	return s != nil && !s.IsClosing()
}

// SessionTransport returns the transport used by a connected session.
func (l *Listener) SessionTransport(sessionID int64) (Transport, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	s, ok := l.sessions[sessionID]
	if !ok {
		return "", false
	}
	return s.TransportKind(), true
}

// CloseSessions stops session admission and closes every pending or connected
// session accepted through any handler. It waits until their
// handlers and disconnect hooks finish and is safe to call more than once.
func (l *Listener) CloseSessions() {
	l.mu.Lock()
	l.closing = true
	sessions := make([]*Session, 0, len(l.sessions)+len(l.pendingSessions))
	for _, sess := range l.sessions {
		sessions = append(sessions, sess)
	}
	for sess := range l.pendingSessions {
		sessions = append(sessions, sess)
	}
	l.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(len(sessions))
	for _, sess := range sessions {
		go func() {
			defer wg.Done()
			sess.beginClose("")
			sess.abortClose()
			sess.closeNow()
			sess.waitClosed()
		}()
	}
	wg.Wait()
	l.sessionHandlers.Wait()
}

// OutboundBacklogForLog returns a single-line description of every session's
// outbound stream channels, reliable datagram protocol queues, and (since the
// last call) how many WebTransport datagrams and stream batches were
// successfully written. Call about once per second for meaningful d_1s / st_1s.
func (l *Listener) OutboundBacklogForLog(now time.Time) string {
	l.mu.RLock()
	n := len(l.sessions)
	if n == 0 {
		l.mu.RUnlock()
		return "sessions=0"
	}
	ids := make([]int64, 0, n)
	for id := range l.sessions {
		ids = append(ids, id)
	}
	sessionsCopy := make(map[int64]*Session, n)
	for id, sess := range l.sessions {
		sessionsCopy[id] = sess
	}
	l.mu.RUnlock()

	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var b strings.Builder
	b.Grow(96 * n)
	fmt.Fprintf(&b, "sessions=%d", n)
	l.outboundLogMu.Lock()
	for _, id := range ids {
		sess := sessionsCopy[id]
		sn := sess.OutboundSnapshot(now)
		delta := l.sampleTrafficCounters(id, trafficCounters{
			datagrams: sess.wireDatagramOK.Load(), streamBatches: sess.streamBatchOK.Load(),
			inboundPackets: sn.InboundPackets, inboundACKs: sn.InboundAckOnly,
		})

		roAge := "-"
		if sn.PendingOrdered > 0 {
			roAge = sn.HeadAgeOrdered.Round(time.Millisecond).String()
		}
		ruAge := "-"
		if sn.PendingUnordered > 0 {
			ruAge = sn.HeadAgeUnordered.Round(time.Millisecond).String()
		}
		fmt.Fprintf(&b, " | s%d[str=%d unrel=%d es=%d es_if=%d ro=%d ro_if=%d ro_age=%s ru=%d ru_if=%d ru_age=%s d_1s=%d st_1s=%d pin_1s=%d ack_1s=%d]",
			id, sn.StreamBatchesQueued, sn.UnreliableQueued,
			sn.EventualQueued, sn.EventualInFlight,
			sn.PendingOrdered, sn.InFlightOrdered, roAge,
			sn.PendingUnordered, sn.InFlightUnordered, ruAge,
			delta.datagrams, delta.streamBatches, delta.inboundPackets, delta.inboundACKs,
		)
	}
	l.outboundLogMu.Unlock()
	return b.String()
}

// SendWrapped delivers a single entity frame to a specific session, applying
// the messageWrapper (e.g. WrapEntityUpdate) if one is configured.
func (l *Listener) SendWrapped(sessionID int64, data []byte) error {
	return l.Send(sessionID, l.wrap(data))
}

// Wrap applies the messageWrapper if one is set, otherwise returns data as-is.
// Exported so the game loop can pre-wrap entity frames before batching.
func (l *Listener) Wrap(data []byte) []byte { return l.wrap(data) }

// SendBatch queues a set of pre-wrapped frames to a specific session. The
// caller is responsible for wrapping each entity frame before enqueueing.
func (l *Listener) SendBatch(sessionID int64, frames [][]byte) error {
	return l.sendBatch(sessionID, frames, false)
}

// SendReplicationBatch queues pre-wrapped frames and reports
// ErrSessionNotFound if the stream closes or refuses the batch. Replication
// can publish visibility and account traffic only after successful admission.
func (l *Listener) SendReplicationBatch(sessionID int64, frames [][]byte) error {
	return l.sendBatch(sessionID, frames, true)
}

func (l *Listener) sendBatch(sessionID int64, frames [][]byte, requireAdmission bool) error {
	if len(frames) == 0 {
		return nil
	}
	if err := validateReliableMessageSizes(frames); err != nil {
		return err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s, ok := l.sessions[sessionID]
	if !ok {
		return fmt.Errorf("%w: %d", ErrSessionNotFound, sessionID)
	}
	if !s.queueStreamWithWakes(frames, nil, nil) && requireAdmission {
		return fmt.Errorf("%w: %d", ErrSessionNotFound, sessionID)
	}
	return nil
}

// SendReliableOrderedBatch queues a set of already-framed state records to a
// specific session over one or more reliable ordered datagrams.
func (l *Listener) SendReliableOrderedBatch(sessionID int64, frames [][]byte) error {
	return l.withDatagramSession(sessionID, reliableDatagrams, func(s *Session) error {
		if len(frames) == 0 {
			return nil
		}
		payloads, err := chunkReliableOrderedDatagramFrames(frames)
		if err != nil {
			return err
		}
		for _, payload := range payloads {
			if err := s.SendReliableOrdered(payload); err != nil {
				return err
			}
		}
		return nil
	})
}

// SendUnreliableStateBatch queues already-framed state records to a specific
// session over one or more raw WebTransport datagrams.
func (l *Listener) SendUnreliableStateBatch(sessionID int64, frames [][]byte) error {
	return l.withDatagramSession(sessionID, rawDatagrams, func(s *Session) error {
		if len(frames) == 0 {
			return nil
		}
		payloads, err := UnreliableStateDatagramPayloads(frames)
		if err != nil {
			return err
		}
		for _, payload := range payloads {
			if err := s.sendUnreliableStateOwned(payload); err != nil {
				return err
			}
		}
		return nil
	})
}

// SendUnreliableStateOwned queues one already-packed raw state datagram payload.
// The caller must own data and must not mutate it after this call.
func (l *Listener) SendUnreliableStateOwned(sessionID int64, data []byte) error {
	return l.withDatagramSession(sessionID, rawDatagrams, func(s *Session) error {
		if err := validateDatagramSize(data); err != nil {
			return err
		}
		return s.sendUnreliableStateOwned(data)
	})
}

// BroadcastBatch wraps all entity frames once, validates them against the
// reliable-message cap, and queues one batch per session. The active transport
// emits the batch using its own reliable delivery rules.
func (l *Listener) BroadcastBatch(deltas [][]byte) error {
	if len(deltas) == 0 {
		return nil
	}
	wrapped := make([][]byte, len(deltas))
	for i, d := range deltas {
		wrapped[i] = l.wrap(d)
	}
	if err := validateReliableMessageSizes(wrapped); err != nil {
		return err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, s := range l.sessions {
		s.SendBatch(wrapped)
	}
	return nil
}

// BroadcastReliableOrderedBatch wraps all entity frames once, packs them into
// one or more reliable ordered datagram payloads, and queues every payload for
// every datagram-capable session. Compact state records should use
// SendReliableOrderedBatch. A pure WebSocket listener returns
// ErrReliableDatagramsNotSupported.
func (l *Listener) BroadcastReliableOrderedBatch(deltas [][]byte) error {
	if err := l.requireDatagramTransport(reliableDatagrams); err != nil {
		return err
	}
	if len(deltas) == 0 {
		return nil
	}
	wrapped := make([][]byte, len(deltas))
	for i, d := range deltas {
		wrapped[i] = l.wrap(d)
	}
	payloads, err := chunkReliableOrderedDatagramFrames(wrapped)
	if err != nil {
		return err
	}
	return l.forDatagramRecipients(nil, reliableDatagrams, func(s *Session) error {
		for _, payload := range payloads {
			if err := s.SendReliableOrdered(payload); err != nil {
				return err
			}
		}
		return nil
	})
}

// BroadcastUnreliableStateBatch wraps entity frames once, packs them into raw
// WebTransport datagrams, and queues every payload for every datagram-capable
// session. A pure WebSocket listener returns ErrUnreliableNotSupported.
func (l *Listener) BroadcastUnreliableStateBatch(deltas [][]byte) error {
	if err := l.requireDatagramTransport(rawDatagrams); err != nil {
		return err
	}
	if len(deltas) == 0 {
		return nil
	}
	wrapped := make([][]byte, len(deltas))
	for i, d := range deltas {
		wrapped[i] = l.wrap(d)
	}
	return l.BroadcastUnreliableStateWrappedBatch(wrapped)
}

// BroadcastUnreliableStateWrappedBatch packs already-framed state records into
// raw WebTransport datagrams and queues every payload for every
// datagram-capable session. A pure WebSocket listener returns
// ErrUnreliableNotSupported.
func (l *Listener) BroadcastUnreliableStateWrappedBatch(frames [][]byte) error {
	if err := l.requireDatagramTransport(rawDatagrams); err != nil {
		return err
	}
	if len(frames) == 0 {
		return nil
	}
	payloads, err := UnreliableStateDatagramPayloads(frames)
	if err != nil {
		return err
	}
	return l.forDatagramRecipients(nil, rawDatagrams, func(s *Session) error {
		for _, payload := range payloads {
			if err := s.sendUnreliableStateOwned(payload); err != nil {
				return err
			}
		}
		return nil
	})
}

// SendUnreliable sends a single datagram to a specific session when supported.
func (l *Listener) SendUnreliable(sessionID int64, data []byte) error {
	return l.withDatagramSession(sessionID, rawDatagrams, func(s *Session) error {
		if err := validateDatagramSize(data); err != nil {
			return err
		}
		return s.SendUnreliable(data)
	})
}

// BroadcastUnreliable sends one datagram to every datagram-capable session. A
// pure WebSocket listener returns ErrUnreliableNotSupported.
func (l *Listener) BroadcastUnreliable(data []byte) error {
	return l.broadcastUnreliable(nil, data)
}

// SendUnreliableTo broadcasts to the listed connected datagram-capable sessions.
func (l *Listener) SendUnreliableTo(ids []int64, data []byte) error {
	return l.broadcastUnreliable(&ids, data)
}

func (l *Listener) broadcastUnreliable(ids *[]int64, data []byte) error {
	if err := l.requireDatagramTransport(rawDatagrams); err != nil {
		return err
	}
	if err := validateDatagramSize(data); err != nil {
		return err
	}
	return l.forDatagramRecipients(ids, rawDatagrams, func(s *Session) error { return s.SendUnreliable(data) })
}

// SendReliableUnordered sends one reliable unordered datagram to a specific session when supported.
func (l *Listener) SendReliableUnordered(sessionID int64, data []byte) error {
	return l.sendReliableDatagram(sessionID, datagramLaneReliableUnordered, data)
}

// BroadcastReliableUnordered sends one reliable unordered datagram to every
// datagram-capable session. A pure WebSocket listener returns
// ErrReliableDatagramsNotSupported.
func (l *Listener) BroadcastReliableUnordered(data []byte) error {
	return l.broadcastReliableDatagram(nil, datagramLaneReliableUnordered, data)
}

// SendReliableUnorderedTo broadcasts to the listed connected datagram-capable sessions.
func (l *Listener) SendReliableUnorderedTo(ids []int64, data []byte) error {
	return l.broadcastReliableDatagram(&ids, datagramLaneReliableUnordered, data)
}

// SendReliableOrdered sends one reliable ordered datagram to a specific session when supported.
func (l *Listener) SendReliableOrdered(sessionID int64, data []byte) error {
	return l.sendReliableDatagram(sessionID, datagramLaneReliableOrdered, data)
}

// BroadcastReliableOrdered sends one reliable ordered datagram to every
// datagram-capable session. A pure WebSocket listener returns
// ErrReliableDatagramsNotSupported.
func (l *Listener) BroadcastReliableOrdered(data []byte) error {
	return l.broadcastReliableDatagram(nil, datagramLaneReliableOrdered, data)
}

// SendReliableOrderedTo broadcasts to the listed connected datagram-capable sessions.
func (l *Listener) SendReliableOrderedTo(ids []int64, data []byte) error {
	return l.broadcastReliableDatagram(&ids, datagramLaneReliableOrdered, data)
}

// SendEventualState sends one state-aware datagram payload with a feedback token.
func (l *Listener) SendEventualState(sessionID int64, token uint64, data []byte) error {
	return l.withDatagramSession(sessionID, reliableDatagrams, func(s *Session) error {
		if err := validateEventualStateDatagramPayloadSize(data); err != nil {
			return err
		}
		return s.SendEventualState(token, data)
	})
}

// SendEventualStateOwned sends one state-aware datagram payload without copying
// data. The caller must own data and must not mutate it after this call.
func (l *Listener) SendEventualStateOwned(sessionID int64, token uint64, data []byte) error {
	return l.withDatagramSession(sessionID, reliableDatagrams, func(s *Session) error {
		if err := validateEventualStateDatagramPayloadSize(data); err != nil {
			return err
		}
		return s.sendEventualStateOwned(token, data)
	})
}

// SendEventualSlabOwned sends one state-aware datagram payload described by
// slab frame offsets without copying bytes, releasing owner once the packet is
// encoded or discarded on error/close/overflow. Keep slab and frames immutable
// until owner.Release. Each frame must lie within the supplied slab.
// Empty batches are skipped. A closing or overflowing queue rejects a nonempty
// batch with ErrSessionNotFound. Skipped and rejected owners are released
// before return, outside the listener lock.
func (l *Listener) SendEventualSlabOwned(sessionID int64, token uint64, slab []byte, frames []SlabFrame, owner Releaser) error {
	var total uint64
	for _, sf := range frames {
		if uint64(sf.Off)+uint64(sf.Len) > uint64(len(slab)) || sf.Off+sf.Len < sf.Off {
			if owner != nil {
				owner.Release()
			}
			return fmt.Errorf("golem/net: datagram frame at %d with length %d outside slab", sf.Off, sf.Len)
		}
		total += uint64(sf.Len)
	}
	if total > uint64(maxEventualStateDatagramPayloadBytes) {
		if owner != nil {
			owner.Release()
		}
		return fmt.Errorf("golem/net: eventual state datagram payload size %d exceeds max %d", total, maxEventualStateDatagramPayloadBytes)
	}
	var accepted bool
	err := l.withDatagramSession(sessionID, reliableDatagrams, func(s *Session) error {
		var err error
		accepted, err = s.queueEventualSlab(token, slab, frames, owner, time.Now(), nil, 0)
		return err
	})
	if !accepted && owner != nil {
		owner.Release()
	}
	return err
}

// ListenAndServe starts the configured integrated listener.
// When StaticDir is configured, non-transport requests are served from that
// directory. When MapDir is configured, map files are served at /maps/.
// Blocks until ctx is cancelled, then shuts down gracefully.
func (l *Listener) ListenAndServe(ctx context.Context) error {
	// Disconnect hooks can still sample the final counters during CloseSessions.
	defer l.udpTransport.Store(nil)
	defer l.CloseSessions()
	mux := l.newServeMux()
	if l.config.Transport == TransportWebTransport {
		return l.listenAndServeWebTransport(ctx, mux)
	}
	return l.listenAndServeWebSocket(ctx, mux)
}

func (l *Listener) listenAndServeWebSocket(ctx context.Context, mux *http.ServeMux) error {
	srv := &http.Server{
		Addr:    l.config.Addr,
		Handler: mux,
	}

	go func() {
		<-ctx.Done()
		srv.Shutdown(context.Background())
	}()

	log.Printf("golem/net: listening transport=%q addr=%q path=%q", l.config.Transport, l.config.Addr, l.config.Path)
	ln, err := net.Listen("tcp", l.config.Addr)
	if err != nil {
		l.signalReady(err)
		return err
	}
	l.signalReady(nil)
	err = srv.Serve(ln)
	if err == http.ErrServerClosed || errors.Is(err, net.ErrClosed) {
		return nil
	}
	if err != nil {
		l.signalReady(err)
		log.Printf("golem/net: listener stopped transport=%q addr=%q path=%q error=%v", l.config.Transport, l.config.Addr, l.config.Path, err)
	}
	return err
}

// WebTransportSocketStats returns cumulative UDP counters in bind order from
// listener startup through session shutdown. It returns nil while inactive.
func (l *Listener) WebTransportSocketStats() []quic.ServerSocketStats {
	if tr := l.udpTransport.Load(); tr != nil {
		return tr.ServerSocketStats()
	}
	return nil
}

func (l *Listener) listenAndServeWebTransport(ctx context.Context, mux *http.ServeMux) error {
	h3 := &http3.Server{
		Addr:    l.config.Addr,
		Handler: mux,
	}
	server := l.WebTransportServer(h3)
	certificate, stamps, err := prepareWebTransportCertificate(l.config)
	if err != nil {
		l.signalReady(err)
		return err
	}
	l.installInitialCertificate(certificate, stamps)
	h3.TLSConfig = newReloadableWebTransportServerTLSConfig(&l.tlsCertificate)
	if l.config.DevSelfSignedCert && len(certificate.hashes) > 0 {
		log.Printf("golem/net: webtransport dev self-signed certificate ready addr=%q hashes=%s", l.config.Addr, formatCertificateHashes(certificate.hashes))
	}
	count := l.config.webTransportSocketCount()
	transport, err := quic.NewServerTransport(l.config.Addr, count)
	if err != nil {
		l.signalReady(err)
		return err
	}
	defer transport.Close()
	config := h3.QUICConfig.Clone()
	config.EnableDatagrams = true
	config.EnableStreamResetPartialDelivery = true
	config.RequireStreamCreditRelease = true
	ln, err := transport.ListenEarly(h3.TLSConfig, config)
	if err != nil {
		l.signalReady(err)
		return err
	}

	// Own acceptance so shutdown cannot race webtransport.Server.Serve startup.
	// Close active connections while the socket can still send their close frames.
	var connections sync.WaitGroup
	defer func() {
		_ = ln.Close()
		_ = server.Close()
		connections.Wait()
	}()
	l.boundAddr.Store(ln.Addr().String())
	l.udpTransport.Store(transport)
	log.Printf("golem/net: WebTransport requested_sockets=%d udp_sockets=%d", count, len(transport.ServerSocketStats()))
	stopReloadPoll := l.startCertificateReloadPoll(ctx)
	defer stopReloadPoll()
	log.Printf("golem/net: listening transport=%q addr=%q path=%q", l.config.Transport, l.config.Addr, l.config.Path)
	l.signalReady(nil)
	for {
		conn, err := ln.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, quic.ErrServerClosed) {
				return nil
			}
			log.Printf("golem/net: listener stopped transport=%q addr=%q path=%q error=%v", l.config.Transport, l.config.Addr, l.config.Path, err)
			return err
		}
		connections.Go(func() {
			defer conn.CloseWithError(0, "")
			if err := server.ServeQUICConn(conn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("golem/net: error serving WebTransport connection: %v", err)
			}
		})
	}
}

func formatCertificateHashes(hashes []CertificateHash) string {
	parts := make([]string, 0, len(hashes))
	for _, hash := range hashes {
		parts = append(parts, fmt.Sprintf("%s:%s", hash.Algorithm, hex.EncodeToString(hash.Value)))
	}
	return strings.Join(parts, ",")
}

func (l *Listener) newServeMux() *http.ServeMux {
	mux := http.NewServeMux()
	if l.config.Transport == TransportWebTransport {
		mux.HandleFunc(l.config.Path, l.handleWebTransport)
	} else {
		mux.HandleFunc(l.config.Path, l.handleWS)
	}
	if l.config.StaticDir != "" {
		mux.Handle("/", http.FileServer(http.Dir(l.config.StaticDir)))
	}
	if l.config.MapDir != "" {
		mux.Handle("/maps/", http.StripPrefix("/maps/", http.FileServer(http.Dir(l.config.MapDir))))
	}
	return mux
}

func (l *Listener) handleWS(w http.ResponseWriter, r *http.Request) {
	if !l.beginSessionHandler() {
		http.Error(w, "realtime server shutting down", http.StatusServiceUnavailable)
		return
	}
	defer l.sessionHandlers.Done()
	// Check the browser origin before OnUpgrade so cross-site pages cannot
	// trigger auth hooks. websocket.Accept below skips its own origin check
	// because this policy replaces it.
	if !l.checkWebSocketOrigin(r) {
		http.Error(w, "websocket origin not allowed", http.StatusForbidden)
		return
	}
	attempt, ok := l.beginAttempt(w, r, TransportWebSocket)
	if !ok {
		return
	}
	// Reports the upgrade on any exit before the session is handed off,
	// including a panic, which net/http recovers.
	defer attempt.abandon()

	// A caller-owned HTTP server may use finite ReadTimeout/WriteTimeout values
	// for ordinary requests. Those connection deadlines otherwise survive the
	// WebSocket upgrade and terminate a healthy long-lived realtime session.
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Time{})
	_ = controller.SetWriteDeadline(time.Time{})

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		logSessionRequest("websocket accept failed", r, TransportWebSocket, "error=%v", err)
		return
	}

	ctx := r.Context()
	id := l.nextID.Add(1)
	sess := newWebSocketSession(id, conn)
	sess.tickStamps = &l.tickStamp
	sess.Data = attempt.data
	sess.RemoteAddr = r.RemoteAddr
	sess.Transport = TransportWebSocket
	l.serveAcceptedSession(ctx, sess, r, attempt)
}

func (l *Listener) handleWebTransport(w http.ResponseWriter, r *http.Request) {
	if !l.beginSessionHandler() {
		http.Error(w, "realtime server shutting down", http.StatusServiceUnavailable)
		return
	}
	defer l.sessionHandlers.Done()
	// Check the origin before OnUpgrade, as handleWS does, so a refused origin
	// never reaches the auth hook.
	if !l.wtCheckOrigin(r) {
		logSessionRequest("refused webtransport origin", r, TransportWebTransport, "")
		http.Error(w, "webtransport origin not allowed", http.StatusForbidden)
		return
	}
	attempt, ok := l.beginAttempt(w, r, TransportWebTransport)
	if !ok {
		return
	}
	defer attempt.abandon()

	server := l.WebTransportServer(nil)
	// Upgrade checks the origin again; give it this decision, so a policy is
	// asked once per request.
	r = r.WithContext(context.WithValue(r.Context(), webTransportOriginKey{}, true))
	wtSession, err := server.Upgrade(w, r)
	if err != nil {
		logSessionRequest("webtransport upgrade failed", r, TransportWebTransport, "error=%v", err)
		http.Error(w, "webtransport_upgrade_failed", http.StatusInternalServerError)
		return
	}
	acceptCtx, cancel := context.WithTimeout(r.Context(), webTransportAcceptStreamTimeout)
	defer cancel()
	stream, err := wtSession.AcceptStream(acceptCtx)
	if err != nil {
		logSessionRequest("webtransport accept stream failed", r, TransportWebTransport, "error=%v", err)
		_ = wtSession.CloseWithError(0, "stream_accept_timeout")
		return
	}
	id := l.nextID.Add(1)
	sess := newWebTransportSession(id, wtSession, stream)
	sess.tickStamps = &l.tickStamp
	sess.Data = attempt.data
	sess.RemoteAddr = r.RemoteAddr
	sess.Transport = TransportWebTransport
	l.serveAcceptedSession(wtSession.Context(), sess, r, attempt)
}

// sendSnapshot writes world data (if any) then entity state to a newly
// connected session. World frames are already fully wrapped by the
// worldSnapshotFunc closure and are written directly — they never pass
// through messageWrapper (which applies entity-only WrapEntityUpdate).
// When interest management is enabled, entity snapshots are skipped;
// the interest system sends initial visibility on the first tick.
// Entity known-state callbacks fire only after every entity frame succeeds.
//
// With a tick stamp set (SetTickStamp), the snapshot is captured together
// with the stamp of the tick it reads (captured again once if a tick began
// meanwhile) and written after that stamp, which becomes the session's last
// stamp: the session is not yet listed, so nothing else is queued for it
// until the snapshot is written.
func (l *Listener) sendSnapshot(ctx context.Context, sess *Session) error {
	var (
		st           *tickStamp
		worldFrames  [][]byte
		entities     [][]byte
		deliveredIDs []int64
	)
	for attempt := 0; ; attempt++ {
		var before *tickStamp
		if sess.tickStamps != nil {
			before = sess.tickStamps.Load()
		}
		var err error
		worldFrames, entities, deliveredIDs, err = l.captureSnapshot(sess.ID)
		if err != nil {
			return err
		}
		if sess.tickStamps != nil {
			st = sess.tickStamps.Load()
		}
		if st == before || attempt == 1 {
			break
		}
	}
	if st != nil {
		sess.streamMu.Lock()
		sess.lastStamp = st
		sess.streamMu.Unlock()
		if err := sess.writeBatch(ctx, [][]byte{st.frame}); err != nil {
			return err
		}
	}
	for _, frame := range worldFrames {
		if err := sess.writeBatch(ctx, [][]byte{frame}); err != nil {
			return err
		}
	}
	if l.interestEnabled {
		return nil
	}
	for _, frame := range entities {
		if err := sess.writeBatch(ctx, [][]byte{frame}); err != nil {
			return err
		}
	}
	if l.entitySnapshotComplete != nil {
		l.entitySnapshotComplete(sess.ID, deliveredIDs)
	}
	return nil
}

// captureSnapshot reads the world frames and the wrapped entity frames of a
// connect snapshot, checking their sizes, and the IDs of the entities from
// entitySnapshotFunc. It writes nothing.
func (l *Listener) captureSnapshot(sessionID int64) (worldFrames, entities [][]byte, deliveredIDs []int64, err error) {
	if l.worldSnapshotFunc != nil {
		worldFrames, err = l.worldSnapshotFunc()
		if err != nil {
			return nil, nil, nil, err
		}
		for _, frame := range worldFrames {
			if err := validateReliableMessageSize(frame); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	if l.interestEnabled {
		return worldFrames, nil, nil, nil
	}
	var raw [][]byte
	if l.entitySnapshotFunc != nil {
		snaps, err := l.entitySnapshotFunc(sessionID)
		if err != nil {
			return nil, nil, nil, err
		}
		deliveredIDs = make([]int64, 0, len(snaps))
		for _, snap := range snaps {
			raw = append(raw, snap.Data)
			deliveredIDs = append(deliveredIDs, snap.EntityID)
		}
	} else if raw, err = l.registry.SnapshotAll(); err != nil {
		return nil, nil, nil, err
	}
	entities = make([][]byte, 0, len(raw))
	for _, data := range raw {
		wrapped := l.wrap(data)
		if err := validateReliableMessageSize(wrapped); err != nil {
			return nil, nil, nil, err
		}
		entities = append(entities, wrapped)
	}
	return worldFrames, entities, deliveredIDs, nil
}

// wrap applies the messageWrapper if one is set, otherwise returns data as-is.
func (l *Listener) wrap(data []byte) []byte {
	if l.messageWrapper != nil {
		return l.messageWrapper(data)
	}
	return data
}

func (l *Listener) beginSessionHandler() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing {
		return false
	}
	// Add while holding the same gate CloseSessions uses to transition into
	// closing. Once closing is visible no later Add can race with Wait.
	l.sessionHandlers.Add(1)
	return true
}

func (l *Listener) beginAcceptedSession(s *Session) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing {
		return false
	}
	l.pendingSessions[s] = struct{}{}
	return true
}

func (l *Listener) addSession(s *Session) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.pendingSessions, s)
	if l.closing {
		return false
	}
	prev, exists := l.sessions[s.ID]
	l.sessions[s.ID] = s
	if exists && prev.TransportKind() != TransportWebTransport {
		l.wsSessions.Add(-1)
	}
	if s.TransportKind() != TransportWebTransport {
		l.wsSessions.Add(1)
	}
	entry := SessionEntry{ID: s.ID, Session: s, Transport: s.TransportKind()}
	if exists {
		idx := sort.Search(len(l.sortedIDs), func(i int) bool { return l.sortedIDs[i] >= s.ID })
		if idx < len(l.sortedIDs) && l.sortedIDs[idx] == s.ID {
			l.sortedSessions[idx] = entry
		}
		return true
	}
	n := len(l.sortedIDs)
	if n == 0 || l.sortedIDs[n-1] < s.ID {
		l.sortedIDs = append(l.sortedIDs, s.ID)
		l.sortedSessions = append(l.sortedSessions, entry)
	} else {
		idx := sort.Search(n, func(i int) bool { return l.sortedIDs[i] >= s.ID })
		l.sortedIDs = append(l.sortedIDs, 0)
		copy(l.sortedIDs[idx+1:], l.sortedIDs[idx:])
		l.sortedIDs[idx] = s.ID
		l.sortedSessions = append(l.sortedSessions, SessionEntry{})
		copy(l.sortedSessions[idx+1:], l.sortedSessions[idx:])
		l.sortedSessions[idx] = entry
	}
	return true
}

func (l *Listener) removeSession(s *Session) {
	l.mu.Lock()
	delete(l.pendingSessions, s)
	if cur, ok := l.sessions[s.ID]; ok && cur == s {
		delete(l.sessions, s.ID)
		if cur.TransportKind() != TransportWebTransport {
			l.wsSessions.Add(-1)
		}
		idx := sort.Search(len(l.sortedIDs), func(i int) bool { return l.sortedIDs[i] >= s.ID })
		if idx < len(l.sortedIDs) && l.sortedIDs[idx] == s.ID {
			copy(l.sortedIDs[idx:], l.sortedIDs[idx+1:])
			l.sortedIDs = l.sortedIDs[:len(l.sortedIDs)-1]
			copy(l.sortedSessions[idx:], l.sortedSessions[idx+1:])
			l.sortedSessions[len(l.sortedSessions)-1] = SessionEntry{}
			l.sortedSessions = l.sortedSessions[:len(l.sortedSessions)-1]
		}
	}
	s.beginClose("")
	l.mu.Unlock()
	l.outboundLogMu.Lock()
	delete(l.trafficPrev, s.ID)
	l.outboundLogMu.Unlock()
	s.shutdown()
}

// sessionAttempt follows one admitted session request from its admission to
// the point where it is handed off as a session or abandoned.
type sessionAttempt struct {
	l       *Listener
	data    any // what OnUpgrade returned
	release func()
	done    bool
}

// beginAttempt admits the request (HTTP 503 when admission refuses it) and
// runs OnUpgrade (HTTP 401 when it refuses). Every attempt it returns must
// end in abandon or handOff.
func (l *Listener) beginAttempt(w http.ResponseWriter, r *http.Request, transport Transport) (*sessionAttempt, bool) {
	a := &sessionAttempt{l: l}
	if l.admitSession != nil {
		release, ok := l.admitSession()
		if !ok {
			logSessionRequest("refused session: no session capacity", r, transport, "")
			http.Error(w, "realtime server busy", http.StatusServiceUnavailable)
			return nil, false
		}
		a.release = release
	}
	authorized := false
	defer func() {
		// Also when OnUpgrade panics.
		if !authorized && a.release != nil {
			a.release()
		}
	}()
	if l.onUpgrade != nil {
		data, err := l.onUpgrade(r)
		if err != nil {
			logSessionRequest("refused session upgrade", r, transport, "error=%v", err)
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return nil, false
		}
		a.data = data
	}
	authorized = true
	return a, true
}

// abandon ends an attempt that will not become a session, once: it reports
// what OnUpgrade accepted to OnUpgradeAbandoned, whose owner then releases
// the admission, or releases it itself when there is nothing to report.
func (a *sessionAttempt) abandon() {
	if a.done {
		return
	}
	a.done = true
	if a.l.onUpgrade != nil && a.l.onUpgradeAbandoned != nil {
		a.l.onUpgradeAbandoned(a.data)
		return
	}
	if a.release != nil {
		a.release()
	}
}

// handOff passes the attempt to the session lifecycle: from here OnConnect
// and OnDisconnect report it.
func (a *sessionAttempt) handOff() { a.done = true }

func logSessionRequest(prefix string, r *http.Request, transport Transport, extra string, args ...any) {
	origin := ""
	host := ""
	remote := ""
	if r != nil {
		origin = r.Header.Get("Origin")
		host = r.Host
		remote = r.RemoteAddr
	}
	msg := fmt.Sprintf("golem/net: %s remote=%q origin=%q host=%q transport=%q", prefix, remote, origin, host, transport)
	if extra != "" {
		msg += " " + fmt.Sprintf(extra, args...)
	}
	log.Print(msg)
}

func (l *Listener) serveAcceptedSession(ctx context.Context, sess *Session, r *http.Request, attempt *sessionAttempt) {
	if l.config.MovementSamples && r != nil && sess.protocol != nil {
		versions := r.URL.Query()["golem_movement"]
		sess.movement = len(versions) == 1 && versions[0] == "1"
	}
	if !l.beginAcceptedSession(sess) {
		sess.beginClose("")
		sess.abortClose()
		sess.closeNow()
		attempt.abandon()
		return
	}
	defer l.removeSession(sess)

	// The abandoned hook runs before the close, which may wait for the client.
	if err := l.sendSnapshot(ctx, sess); err != nil {
		log.Printf("golem/net: session %d setup failed: snapshot remote=%q transport=%q error=%v", sess.ID, sess.RemoteAddr, sess.TransportKind(), err)
		attempt.abandon()
		sess.Close()
		return
	}
	origin := ""
	host := ""
	if r != nil {
		origin = r.Header.Get("Origin")
		host = r.Host
	}
	if !l.addSession(sess) {
		attempt.abandon()
		sess.Close()
		return
	}
	log.Printf("golem/net: session %d accepted remote=%q origin=%q host=%q transport=%q", sess.ID, sess.RemoteAddr, origin, host, sess.TransportKind())
	attempt.handOff()
	if l.onConnect != nil {
		l.onConnect(sess)
	}
	group := &l.writers[uint64(sess.ID)%uint64(len(l.writers))]
	go group.serve(ctx, sess)
	sess.readPump(ctx, l.onMessage, l.onDatagram, l.onReliableUnordered, l.onReliableOrdered, l.onEventualStateFeedback, l.onSpaceAck, l.onEntityResync)
	log.Printf("golem/net: session %d disconnected remote=%q transport=%q", sess.ID, sess.RemoteAddr, sess.TransportKind())
	if l.onDisconnect != nil {
		l.onDisconnect(sess)
	}
}

// ConfigureWebTransportHTTP3Server applies the HTTP/3 settings required by golem WebTransport handlers.
// Use the HTTP/3 server type from github.com/demiurgos-hub/quic-go/http3.
// Without a caller-owned QUICConfig, it enables ten-second transport keepalives
// so unchanged game state does not expire an otherwise healthy session.
// An explicit QUICConfig is preserved, including a zero KeepAlivePeriod.
func ConfigureWebTransportHTTP3Server(h3 *http3.Server) *http3.Server {
	if h3 == nil {
		h3 = &http3.Server{}
	}
	if h3.QUICConfig == nil {
		h3.QUICConfig = &quic.Config{KeepAlivePeriod: 10 * time.Second}
	}
	h3.EnableDatagrams = true
	webtransport.ConfigureHTTP3Server(h3)
	return h3
}

// WebTransportServer returns the configured WebTransport server for callers
// that mount the listener on a caller-owned HTTP/3 server from
// github.com/demiurgos-hub/quic-go/http3. Callers own TLS configuration
// and server startup. Callers using ServeQUICConn directly
// must set EnableDatagrams, EnableStreamResetPartialDelivery and
// RequireStreamCreditRelease to true before listening. Serve sets all three.
func (l *Listener) WebTransportServer(h3 *http3.Server) *webtransport.Server {
	if l.config.Transport != TransportWebTransport {
		return nil
	}
	return l.ensureWebTransportServer(h3)
}

func (l *Listener) ensureWebTransportServer(h3 *http3.Server) *webtransport.Server {
	if l.wtServer != nil {
		if h3 != nil {
			l.wtServer.H3 = ConfigureWebTransportHTTP3Server(h3)
		}
		return l.wtServer
	}
	l.wtServer = &webtransport.Server{
		H3:          ConfigureWebTransportHTTP3Server(h3),
		CheckOrigin: l.upgradeCheckOrigin,
	}
	return l.wtServer
}

// newAllowedOriginSet canonicalizes WebTransportAllowedOrigins. Invalid
// entries are skipped, and logged when logInvalid is set (the WebTransport
// policy logs them, so the WebSocket policy built from the same list does not
// repeat the warning).
func newAllowedOriginSet(origins []string, logInvalid bool) map[string]struct{} {
	allowed := make(map[string]struct{}, len(origins))
	for _, origin := range origins {
		canonical, ok := canonicalWebTransportOrigin(origin)
		if !ok {
			if logInvalid {
				log.Printf("golem/net: ignoring invalid WebTransport allowed origin %q", origin)
			}
			continue
		}
		allowed[canonical] = struct{}{}
	}
	return allowed
}

// originInSet reports whether the Origin header exactly matches a configured
// allowed origin (scheme and host compared case-insensitively).
func originInSet(origin string, allowed map[string]struct{}) bool {
	canonical, ok := canonicalWebTransportOrigin(origin)
	if !ok {
		return false
	}
	_, found := allowed[canonical]
	return found
}

// parseRequestOrigin parses a non-empty Origin header. When the value is not a
// usable origin it returns nil and the rejection reason.
func parseRequestOrigin(origin string) (*url.URL, string) {
	u, err := url.Parse(origin)
	if err != nil {
		return nil, fmt.Sprintf("invalid Origin header: %v", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, "missing origin scheme or host"
	}
	return u, ""
}

func (l *Listener) checkWebSocketOrigin(r *http.Request) bool {
	if l.wsCheckOrigin(r) {
		return true
	}
	if l.wsCheckOriginCustom {
		logSessionRequest("rejected websocket origin", r, TransportWebSocket, "policy=custom")
	}
	return false
}

// newWebSocketCheckOrigin builds the default WebSocket origin policy. It
// accepts requests without an Origin header (native clients), same-origin
// requests (Origin host:port equals Host), origins listed in
// WebTransportAllowedOrigins, any-scheme same-hostname origins when
// WebTransportAllowSameHostOrigin is set, and requests where both the origin
// and the request host are loopback. DevSelfSignedCert does not affect it.
func newWebSocketCheckOrigin(cfg Config) func(*http.Request) bool {
	allowedOrigins := newAllowedOriginSet(cfg.WebTransportAllowedOrigins, false)
	allowSameHost := cfg.WebTransportAllowSameHostOrigin

	return func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		u, reason := parseRequestOrigin(origin)
		if u == nil {
			log.Printf("golem/net: rejected WebSocket origin %q for host %q: %s", origin, r.Host, reason)
			return false
		}
		if equalASCIIFold(u.Host, r.Host) {
			return true
		}
		if originInSet(origin, allowedOrigins) {
			return true
		}
		originHost := u.Hostname()
		// url.URL.Hostname strips the port and IPv6 brackets from Host.
		requestHost := (&url.URL{Host: r.Host}).Hostname()
		if allowSameHost && equalASCIIFold(originHost, requestHost) {
			return true
		}
		if isLoopbackHost(originHost) && isLoopbackHost(requestHost) {
			return true
		}
		if allowSameHost {
			log.Printf("golem/net: rejected WebSocket origin %q for host %q: origin hostname %q does not match request hostname %q and origin does not match WebTransportAllowedOrigins", origin, r.Host, originHost, requestHost)
			return false
		}
		log.Printf("golem/net: rejected WebSocket origin %q for host %q: origin is not same host and does not match WebTransportAllowedOrigins", origin, r.Host)
		return false
	}
}

func newWebTransportCheckOrigin(cfg Config) func(*http.Request) bool {
	allowedOrigins := newAllowedOriginSet(cfg.WebTransportAllowedOrigins, true)

	return func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		u, reason := parseRequestOrigin(origin)
		if u == nil {
			log.Printf("golem/net: rejected WebTransport origin %q for host %q: %s", origin, r.Host, reason)
			return false
		}
		if equalASCIIFold(u.Host, r.Host) {
			return true
		}
		if originInSet(origin, allowedOrigins) {
			return true
		}

		originHost := u.Hostname()
		requestHost := requestHostname(r.Host)
		sameHostname := equalASCIIFold(originHost, requestHost)
		if cfg.WebTransportAllowSameHostOrigin {
			if sameHostname && equalASCIIFold(u.Scheme, "https") {
				return true
			}
			if sameHostname && !cfg.DevSelfSignedCert {
				log.Printf("golem/net: rejected WebTransport origin %q for host %q: same-host mode requires https origin", origin, r.Host)
				return false
			}
		}

		if !cfg.DevSelfSignedCert {
			if cfg.WebTransportAllowSameHostOrigin {
				log.Printf("golem/net: rejected WebTransport origin %q for host %q: origin hostname %q does not match request hostname %q", origin, r.Host, originHost, requestHost)
				return false
			}
			if len(allowedOrigins) > 0 {
				log.Printf("golem/net: rejected WebTransport origin %q for host %q: origin is not same host and does not match WebTransportAllowedOrigins", origin, r.Host)
				return false
			}
			log.Printf("golem/net: rejected WebTransport origin %q for host %q: origin is not same host and is not configured as allowed", origin, r.Host)
			return false
		}
		if isLoopbackHost(originHost) && isLoopbackHost(requestHost) {
			return true
		}
		log.Printf("golem/net: rejected WebTransport origin %q for host %q: DevSelfSignedCert only allows loopback cross-port origins", origin, r.Host)
		return false
	}
}

func canonicalWebTransportOrigin(origin string) (string, bool) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	if u.User != nil {
		return "", false
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), true
}

func requestHostname(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err == nil {
		return host
	}
	return hostport
}

func isLoopbackHost(host string) bool {
	if equalASCIIFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func equalASCIIFold(s string, t string) bool {
	if len(s) != len(t) {
		return false
	}
	for i := 0; i < len(s); i++ {
		a, b := s[i], t[i]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

// datagramCapability describes admission to an existing session lane, not payload ownership.
type datagramCapability uint8

const (
	rawDatagrams datagramCapability = iota
	reliableDatagrams
)

func (c datagramCapability) unsupported() error {
	if c == rawDatagrams {
		return ErrUnreliableNotSupported
	}
	return ErrReliableDatagramsNotSupported
}

func (c datagramCapability) supported(s *Session) bool {
	if c == rawDatagrams {
		return s.SupportsUnreliable()
	}
	return s.SupportsReliableDatagrams()
}

func (l *Listener) requireDatagramTransport(capability datagramCapability) error {
	if l.config.Transport != TransportWebTransport {
		return capability.unsupported()
	}
	return nil
}

func (l *Listener) withDatagramSession(id int64, capability datagramCapability, send func(*Session) error) error {
	if err := l.requireDatagramTransport(capability); err != nil {
		return err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s, ok := l.sessions[id]
	if !ok {
		return fmt.Errorf("%w: %d", ErrSessionNotFound, id)
	}
	if !capability.supported(s) {
		return capability.unsupported()
	}
	return send(s)
}

// forDatagramRecipients runs after caller-specific preparation. The primary
// transport check must happen before preparation, even with no recipients.
// A nil pointer selects the whole listener. A supplied list may itself be empty.
func (l *Listener) forDatagramRecipients(ids *[]int64, capability datagramCapability, send func(*Session) error) error {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if ids != nil {
		for _, id := range *ids {
			if s := l.sessions[id]; s != nil && capability.supported(s) {
				if err := send(s); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, s := range l.sessions {
		if !capability.supported(s) {
			continue
		}
		if err := send(s); err != nil {
			return err
		}
	}
	return nil
}

func (l *Listener) sendReliableDatagram(id int64, lane datagramLane, data []byte) error {
	return l.withDatagramSession(id, reliableDatagrams, func(s *Session) error {
		if err := validateReliableDatagramMessageSize(lane, data); err != nil {
			return err
		}
		return s.queueReliable(lane, data)
	})
}

func (l *Listener) broadcastReliableDatagram(ids *[]int64, lane datagramLane, data []byte) error {
	if err := l.requireDatagramTransport(reliableDatagrams); err != nil {
		return err
	}
	if err := validateReliableDatagramMessageSize(lane, data); err != nil {
		return err
	}
	return l.forDatagramRecipients(ids, reliableDatagrams, func(s *Session) error { return s.queueReliable(lane, data) })
}
