package golemclient

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

const gameClientInboundQueueSize = 1024

type inboundEventKind uint8

const (
	inboundEventStream inboundEventKind = iota + 1
	inboundEventCompactState
)

type inboundEvent struct {
	kind inboundEventKind
	data []byte
}

type inboundDispatcher struct {
	events  chan inboundEvent
	done    chan struct{}
	stopped chan struct{}
	once    sync.Once
	// space is this connection's open space transition (dispatcher-only).
	space spaceTransitionState
	// transition is the latest space transition announced on this connection
	// (dispatcher-only). It survives SpaceSettled; datagram event records
	// tagged with an older transition (untagged ones count as 0) are dropped.
	transition uint64
	streamTick uint64 // stream ordering is independent of the latest datagram
}

// newInboundDispatcher creates a paused serialized inbound event dispatcher.
func newInboundDispatcher() *inboundDispatcher {
	return &inboundDispatcher{
		events:  make(chan inboundEvent, gameClientInboundQueueSize),
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
}

// start begins delivering queued inbound events.
func (d *inboundDispatcher) start(c *GameClient) {
	go d.run(c)
}

// enqueue copies and queues one inbound transport payload for serialized delivery.
func (d *inboundDispatcher) enqueue(kind inboundEventKind, data []byte) {
	if d == nil {
		return
	}
	event := inboundEvent{kind: kind, data: append([]byte(nil), data...)}
	select {
	case <-d.done:
	case d.events <- event:
	}
}

// stop prevents future queued events from reaching generated managers.
func (d *inboundDispatcher) stop() {
	if d == nil {
		return
	}
	d.once.Do(func() { close(d.done) })
}

// isDone reports whether the dispatcher has been stopped.
func (d *inboundDispatcher) isDone() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

// run processes inbound events until the dispatcher is stopped.
func (d *inboundDispatcher) run(c *GameClient) {
	defer close(d.stopped)
	for {
		select {
		case <-d.done:
			return
		case event := <-d.events:
			c.dispatchInboundEvent(d, event)
		}
	}
}

// GameClient owns the active transport and routes decoded updates to generated managers.
type GameClient struct {
	entities EntityManagerLike
	world    WorldManagerLike
	events   EventManagerLike

	decodeEntity  func([]byte) (any, error)
	decodeWorld   func([]byte) (any, error)
	encodeCommand func(any) ([]byte, error)
	encodePacket  func([][]byte) ([]byte, error)
	createChannel ChannelFactory
	supports      func(TransportKind) bool

	mu                 sync.Mutex
	dispatchMu         sync.Mutex
	cleanupMu          sync.Mutex
	clearPending       bool
	channel            ReliableMessageChannel
	inbound            *inboundDispatcher
	onOpen             func()
	onClose            func(DisconnectInfo)
	onSpaceChanged     func(oldSpace, newSpace SpaceID)
	space              SpaceID
	lastErr            error
	closedCh           chan struct{}
	generation         uint64
	attemptCancel      context.CancelFunc
	connectedTransport TransportKind
	affinityKey        string
	affinityTransport  TransportKind
	now                func() time.Time
	serverClock        ServerTickClock
}

// NewGameClient creates a client wired to generated managers and codecs.
func NewGameClient(options GameClientOptions) *GameClient {
	create := options.CreateChannel
	if create == nil {
		create = DialChannel
	}
	supports := options.SupportsTransport
	if supports == nil {
		supports = builtinSupportsTransport
	}
	c := &GameClient{
		entities:      options.EntityManager,
		world:         options.WorldManager,
		events:        options.EventManager,
		decodeEntity:  options.DecodeEntity,
		decodeWorld:   options.DecodeWorld,
		encodeCommand: options.EncodeCommand,
		encodePacket:  options.EncodePacket,
		createChannel: create,
		supports:      supports,
		closedCh:      make(chan struct{}),
		now:           options.Now,
	}
	if c.now == nil {
		c.now = time.Now
	}
	if notifier, ok := options.EntityManager.(EntityResyncNotifier); ok {
		notifier.OnResyncNeeded(c.requestEntityResync)
	}
	return c
}

// requestEntityResync asks the server for a full state of entityID after the
// entity manager evicted compact records held for it. It runs on the inbound
// dispatcher goroutine and does nothing while disconnected. A failed send
// fails the connection: the entity would otherwise stay without state.
func (c *GameClient) requestEntityResync(entityID int64) {
	c.mu.Lock()
	channel := c.channel
	d := c.inbound
	c.mu.Unlock()
	if channel == nil {
		return
	}
	if err := channel.Send(netwire.AppendEntityResyncControl(nil, entityID)); err != nil {
		c.failConnection(d, sanitizeURLError(err))
	}
}

// Entities returns the generated entity manager.
func (c *GameClient) Entities() EntityManagerLike { return c.entities }

// World returns the generated world manager, if configured.
func (c *GameClient) World() WorldManagerLike { return c.world }

// Events returns the generated event manager, if configured.
func (c *GameClient) Events() EventManagerLike { return c.events }

// ConnectedTransport returns the transport of the currently open channel, or
// the empty string while disconnected.
func (c *GameClient) ConnectedTransport() TransportKind {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connectedTransport
}

func (c *GameClient) supportsTransport(transport TransportKind) bool {
	return c.supports != nil && c.supports(transport)
}

// OnConnect registers a callback fired when the transport opens.
func (c *GameClient) OnConnect(fn func()) { c.onOpen = fn }

// OnDisconnect registers a callback fired when the transport closes (remote or
// local). Local GameClient.Disconnect emits exactly one clean notify for a live
// session; a subsequent Connect tears down any prior live session the same way
// before dialing (see Disconnect).
func (c *GameClient) OnDisconnect(fn func(DisconnectInfo)) { c.onClose = fn }

// ConnectURL opens a WebSocket connection to url.
func (c *GameClient) ConnectURL(ctx context.Context, url string) error {
	return c.Connect(ctx, ConnectOptions{Transport: TransportWebSocket, URL: url})
}

// Connect opens a transport connection.
// If a session is already live, Disconnect runs first and emits one clean
// OnDisconnect for that prior session before the new dial.
func (c *GameClient) Connect(ctx context.Context, options ConnectOptions) error {
	if options.Transport == "" {
		options.Transport = TransportWebSocket
	}
	ctx, generation, finish := c.beginConnect(ctx, true)
	defer finish()
	if err := validateConnectOptions(options); err != nil {
		return err
	}

	redacted := RedactURL(options.URL)
	channel, err := c.dialCandidate(ctx, generation, options)
	if err != nil {
		err = sanitizeURLError(err)
		log.Printf("golem-go-client: connect failed transport=%s url=%q error=%v", options.Transport, redacted, err)
		return err
	}
	if err := c.installChannel(generation, channel, options, ""); err != nil {
		_ = channel.Close()
		return err
	}
	return nil
}

func (c *GameClient) beginConnect(parent context.Context, resetAffinity bool) (context.Context, uint64, func()) {
	c.Disconnect()
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	c.mu.Lock()
	c.generation++
	generation := c.generation
	c.attemptCancel = cancel
	if resetAffinity {
		c.affinityKey = ""
		c.affinityTransport = ""
	}
	c.mu.Unlock()
	return ctx, generation, func() {
		cancel()
		c.mu.Lock()
		if c.generation == generation {
			c.attemptCancel = nil
		}
		c.mu.Unlock()
	}
}

type channelDialResult struct {
	channel ReliableMessageChannel
	err     error
}

func (c *GameClient) dialCandidate(ctx context.Context, generation uint64, options ConnectOptions) (ReliableMessageChannel, error) {
	results := make(chan channelDialResult, 1)
	go func() {
		channel, err := c.createChannel(ctx, cloneConnectOptions(options))
		results <- channelDialResult{channel: channel, err: err}
	}()

	var result channelDialResult
	select {
	case <-ctx.Done():
		// A custom factory may observe cancellation but return late. Wait for it
		// and synchronously close any channel it created before a plan advances
		// to the next resolver or physical dial.
		result = <-results
		if result.channel != nil {
			_ = result.channel.Close()
		}
		return nil, sanitizeURLError(ctx.Err())
	case result = <-results:
	}

	if err := ctx.Err(); err != nil {
		if result.channel != nil {
			_ = result.channel.Close()
		}
		return nil, sanitizeURLError(err)
	}
	if result.err != nil {
		if result.channel != nil {
			_ = result.channel.Close()
		}
		return nil, sanitizeURLError(result.err)
	}
	if result.channel == nil {
		return nil, errors.New("golem-go-client: channel factory returned a nil channel")
	}
	c.mu.Lock()
	current := c.generation == generation
	c.mu.Unlock()
	if !current {
		_ = result.channel.Close()
		return nil, context.Canceled
	}
	if !result.channel.Connected() {
		_ = result.channel.Close()
		return nil, errors.New("golem-go-client: channel factory returned before the transport opened")
	}
	return result.channel, nil
}

func (c *GameClient) installChannel(generation uint64, channel ReliableMessageChannel, options ConnectOptions, planKey string) error {
	inbound := newInboundDispatcher()
	var lifecycleMu sync.Mutex
	installed := false
	closed := false
	opened := false
	openNotified := false
	var earlyCloseErr error

	notifyOpen := func() {
		var onOpen func()
		c.mu.Lock()
		if c.generation == generation && c.channel == channel {
			c.connectedTransport = options.Transport
			if planKey != "" && options.Transport == TransportWebSocket {
				c.affinityKey = planKey
				c.affinityTransport = TransportWebSocket
			}
			onOpen = c.onOpen
		}
		c.mu.Unlock()
		if onOpen != nil {
			onOpen()
		}
	}

	channel.OnClose(func(info DisconnectInfo) {
		info.Err = sanitizeURLError(info.Err)
		lifecycleMu.Lock()
		closed = true
		if earlyCloseErr == nil {
			earlyCloseErr = info.Err
		}
		active := installed
		lifecycleMu.Unlock()
		if !active {
			inbound.stop()
			return
		}

		var shouldNotify bool
		var onClose func(DisconnectInfo)
		c.mu.Lock()
		if c.generation == generation && c.channel == channel {
			c.channel = nil
			if c.inbound == inbound {
				c.inbound = nil
			}
			c.connectedTransport = ""
			c.space = 0
			c.serverClock.Reset()
			shouldNotify = true
			c.lastErr = info.Err
			closeOnce(&c.closedCh)
			onClose = c.onClose
		}
		c.mu.Unlock()
		inbound.stop()
		if shouldNotify {
			c.clearEntities()
			log.Printf("golem-go-client: disconnect was_clean=%v error=%v", info.WasClean, info.Err)
			if onClose != nil {
				onClose(info)
			}
		}
	})
	channel.OnUnreliableStateMessage(func(data []byte) {
		inbound.enqueue(inboundEventCompactState, data)
	})
	channel.OnReliableUnorderedMessage(func(data []byte) {
		inbound.enqueue(inboundEventCompactState, data)
	})
	channel.OnReliableOrderedMessage(func(data []byte) {
		inbound.enqueue(inboundEventCompactState, data)
	})
	channel.OnEventualStateMessage(func(data []byte) {
		inbound.enqueue(inboundEventCompactState, data)
	})
	channel.OnMessage(func(data []byte) {
		inbound.enqueue(inboundEventStream, data)
	})
	channel.OnOpen(func() {
		lifecycleMu.Lock()
		opened = true
		shouldNotify := installed && !closed && !openNotified
		if shouldNotify {
			openNotified = true
		}
		lifecycleMu.Unlock()
		if shouldNotify {
			notifyOpen()
		}
	})

	lifecycleMu.Lock()
	if closed || !channel.Connected() {
		err := earlyCloseErr
		lifecycleMu.Unlock()
		inbound.stop()
		if err != nil {
			return fmt.Errorf("golem-go-client: transport closed before client callback installation: %w", err)
		}
		return errors.New("golem-go-client: transport closed before client callback installation")
	}
	c.mu.Lock()
	if c.generation != generation {
		c.mu.Unlock()
		lifecycleMu.Unlock()
		inbound.stop()
		return context.Canceled
	}
	c.channel = channel
	c.inbound = inbound
	c.connectedTransport = options.Transport
	c.space = 0
	c.serverClock.Reset()
	c.lastErr = nil
	c.closedCh = make(chan struct{})
	installed = true
	shouldNotifyOpen := opened && !openNotified
	if shouldNotifyOpen {
		openNotified = true
	}
	c.mu.Unlock()
	lifecycleMu.Unlock()

	inbound.start(c)
	if shouldNotifyOpen {
		notifyOpen()
	}
	log.Printf("golem-go-client: connected transport=%s url=%q", options.Transport, RedactURL(options.URL))
	return nil
}

// Disconnect closes the active transport, if any.
//
// API contract: for a live local teardown, Disconnect emits exactly one
// OnDisconnect with WasClean=true. The channel pointer is cleared before
// Close so the transport OnClose path does not double-notify; a second
// Disconnect with no active session is a no-op (no extra notify). Connect
// calls Disconnect first, so replacing a live session also yields one clean
// OnDisconnect for the old session before the new dial.
func (c *GameClient) Disconnect() {
	c.mu.Lock()
	c.generation++
	cancel := c.attemptCancel
	c.attemptCancel = nil
	channel := c.channel
	inbound := c.inbound
	c.channel = nil
	c.inbound = nil
	c.connectedTransport = ""
	c.space = 0
	c.serverClock.Reset()
	shouldNotify := channel != nil
	onClose := c.onClose
	if shouldNotify {
		c.lastErr = nil
		closeOnce(&c.closedCh)
	}
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if inbound != nil {
		inbound.stop()
	}
	if channel != nil {
		_ = channel.Close()
	}
	if shouldNotify {
		c.clearEntities()
		if onClose != nil {
			log.Printf("golem-go-client: disconnect was_clean=%v error=%v", true, nil)
			onClose(DisconnectInfo{WasClean: true})
		}
	}
}

// failConnection closes the connection served by dispatcher d with err and
// reports one unclean OnDisconnect. It runs on the dispatcher goroutine.
func (c *GameClient) failConnection(d *inboundDispatcher, err error) {
	c.mu.Lock()
	channel := c.channel
	if c.inbound != d || channel == nil {
		c.mu.Unlock()
		return
	}
	c.generation++
	cancel := c.attemptCancel
	c.attemptCancel = nil
	c.channel = nil
	c.inbound = nil
	c.connectedTransport = ""
	c.space = 0
	c.serverClock.Reset()
	c.lastErr = err
	closeOnce(&c.closedCh)
	onClose := c.onClose
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	d.stop()
	_ = channel.Close()
	c.clearEntities()
	log.Printf("golem-go-client: disconnect was_clean=%v error=%v", false, err)
	if onClose != nil {
		onClose(DisconnectInfo{Err: err})
	}
}

// Disconnect can run inside an entity callback. Defer clearing in that case
// and when a transport closes concurrently with delivery. cleanupMu orders
// the last pending check with releasing dispatchMu so a clear cannot get lost.
func (c *GameClient) clearEntities() {
	if _, ok := c.entities.(clearableEntityManager); !ok {
		return
	}
	c.cleanupMu.Lock()
	c.clearPending = true
	acquired := c.dispatchMu.TryLock()
	c.cleanupMu.Unlock()
	if acquired {
		c.finishDispatch()
	}
}

func (c *GameClient) finishDispatch() {
	c.cleanupMu.Lock()
	for c.clearPending {
		c.clearPending = false
		c.cleanupMu.Unlock()
		c.entities.(clearableEntityManager).Clear()
		c.cleanupMu.Lock()
	}
	c.dispatchMu.Unlock()
	c.cleanupMu.Unlock()
}

// Send encodes and sends a command over the reliable unordered datagram lane
// when available, or over the reliable stream otherwise.
func (c *GameClient) Send(command any) error {
	return c.sendCommand(command, false)
}

// SendOrdered encodes and sends a command over the reliable ordered datagram
// lane when available, or over the reliable stream otherwise.
func (c *GameClient) SendOrdered(command any) error {
	return c.sendCommand(command, true)
}

func (c *GameClient) sendCommand(command any, ordered bool) error {
	c.mu.Lock()
	channel := c.channel
	c.mu.Unlock()
	if channel == nil || !channel.Connected() {
		return nil
	}

	if c.encodeCommand == nil {
		return errors.New("golem-go-client: command codec is not configured")
	}
	frame, err := c.encodeCommand(command)
	if err != nil {
		return err
	}

	if maxDatagramBytes := channel.MaxDatagramBytes(); maxDatagramBytes > 0 {
		lane := datagramLaneReliableUnordered
		laneName := "reliable unordered"
		if ordered {
			lane = datagramLaneReliableOrdered
			laneName = "reliable ordered"
		}
		maxPayloadBytes, _ := netwire.PayloadBudget(maxDatagramBytes, lane)
		if len(frame) > maxPayloadBytes {
			return fmt.Errorf(
				"golem-go-client: encoded %s command size %d exceeds max payload %d",
				laneName,
				len(frame),
				maxPayloadBytes,
			)
		}
		if ordered {
			return sanitizeURLError(channel.SendReliableOrdered(frame))
		}
		return sanitizeURLError(channel.SendReliableUnordered(frame))
	}

	if c.encodePacket == nil {
		return errors.New("golem-go-client: command codec is not configured")
	}
	packet, err := c.encodePacket([][]byte{frame})
	if err != nil {
		return err
	}
	if maxBytes := channel.MaxMessageBytes(); maxBytes > 0 && len(packet) > maxBytes {
		return fmt.Errorf("golem-go-client: encoded packet size %d exceeds max reliable message %d", len(packet), maxBytes)
	}
	return sanitizeURLError(channel.Send(packet))
}

// dispatchInboundEvent applies one inbound event under the client dispatch lock.
func (c *GameClient) dispatchInboundEvent(dispatcher *inboundDispatcher, event inboundEvent) {
	select {
	case <-dispatcher.done:
		return
	default:
	}
	c.dispatchMu.Lock()
	defer c.finishDispatch()
	select {
	case <-dispatcher.done:
		return
	default:
	}
	switch event.kind {
	case inboundEventStream:
		c.handleMessage(dispatcher, event.data)
	case inboundEventCompactState:
		if _, low, timed := netwire.SplitMovementBatch(event.data); timed {
			// The first datagram may precede the full-width stream anchor.
			if dispatcher.streamTick == 0 {
				c.holdCompactStateBatch(dispatcher, event.data)
				return
			}
			c.observeMovement(dispatcher, low)
		}
		if dispatcher.space.open {
			c.holdCompactStateBatch(dispatcher, event.data)
			return
		}
		c.handleCompactStateBatch(dispatcher, event.data)
	}
}

// handleMessage applies every ServerMessage field of one stream frame in order.
// Space fields are identified by field number; their payloads may be empty.
func (c *GameClient) handleMessage(d *inboundDispatcher, data []byte) {
	messages, err := decodeServerMessages(data)
	if err != nil {
		c.setLastErr(err)
		return
	}
	for _, msg := range messages {
		if d.isDone() {
			return
		}
		switch msg.Field {
		case serverMessageSpaceChangedField:
			space, transition := decodeSpaceChanged(msg.Payload)
			c.applySpaceChanged(d, space, transition)
		case serverMessageSpaceSettledField:
			c.applySpaceSettled(d, decodeSpaceSettled(msg.Payload))
		case serverMessageWorldClearedField:
			c.applyWorldCleared(decodeWorldCleared(msg.Payload))
		case serverMessageServerTickField:
			c.applyServerTick(d, msg.Payload)
			if d.streamTick != 0 && !d.space.open && len(d.space.held) > 0 {
				held := d.space.held
				d.space = spaceTransitionState{}
				for _, batch := range held {
					if d.isDone() {
						return
					}
					c.handleCompactStateBatch(d, batch)
				}
			}
		case serverMessageEntityField:
			// Entity, world and event fields with an empty payload carry nothing.
			if len(msg.Payload) > 0 && c.decodeEntity != nil && c.entities != nil {
				update, err := c.decodeEntity(msg.Payload)
				if err == nil {
					if timed, ok := c.entities.(TimedEntityManager); ok && d != nil {
						timed.ApplyTimedUpdate(update, d.streamTick)
					} else {
						c.entities.ApplyUpdate(update)
					}
				} else {
					c.setLastErr(err)
				}
			}
		case serverMessageWorldField:
			if len(msg.Payload) > 0 && c.decodeWorld != nil && c.world != nil {
				update, err := c.decodeWorld(msg.Payload)
				if err == nil {
					c.world.ApplyUpdate(update)
				} else {
					c.setLastErr(err)
				}
			}
		case serverMessageEventField:
			if len(msg.Payload) > 0 && c.events != nil {
				c.events.ApplyRaw(msg.Payload)
			}
		}
	}
}

// handleCompactStateBatch applies every frame of one datagram batch. A callback
// that disconnects stops dispatcher d, and the remaining frames are skipped.
// Event records tagged with a transition older than the connection's current
// one belong to a space the session already left and are dropped, as are
// malformed event records.
func (c *GameClient) handleCompactStateBatch(d *inboundDispatcher, data []byte) {
	if frames, low, timed := netwire.SplitMovementBatch(data); timed {
		c.applyMovementFrames(d, frames, low)
		return
	}
	_ = decodeLengthPrefixedFrames(data, func(frame []byte) {
		if d != nil && d.isDone() {
			return
		}
		if len(frame) > 0 && frame[0] == netwire.EventRecordTag {
			transition, event, ok := netwire.EventRecordTransition(frame)
			if !ok || (d != nil && transition < d.transition) {
				return
			}
			if c.events != nil {
				c.events.ApplyRaw(event)
			}
			return
		}
		if c.entities != nil {
			c.entities.ApplyCompactUpdate(frame)
		}
	})
}

// setLastErr records the last asynchronous client error.
func (c *GameClient) setLastErr(err error) {
	c.mu.Lock()
	c.lastErr = err
	c.mu.Unlock()
}

func closeOnce(ch *chan struct{}) {
	select {
	case <-*ch:
	default:
		close(*ch)
	}
}
