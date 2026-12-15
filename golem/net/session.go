package net

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/quic-go/webtransport-go"
)

const sendBufSize = 512

type sessionCloseState struct {
	reason string
}

// Session represents a single connected client on the active integrated transport.
type Session struct {
	ID         int64
	Data       any    // game-specific state; set from OnUpgrade return value before OnConnect fires
	RemoteAddr string // client address from the upgrade request; set before OnConnect
	// Transport reports the physical transport selected before OnConnect.
	// Changing it does not alter runtime routing or transport capabilities.
	Transport Transport

	actualTransport Transport
	reliable        reliableMessageChannel
	datagrams       datagramChannel
	protocol        *datagramProtocolState
	protocolMu      sync.Mutex
	closeTransport  func() error
	abortTransport  func()
	streamSend      chan [][]byte
	streamCache     *streamCache
	// tickStamps is the listener's tick stamp (nil for sessions made without
	// a listener). streamMu orders the stamp check with the enqueue, so a
	// message queued concurrently cannot overtake the stamp it follows;
	// lastStamp is the stamp this session received last.
	tickStamps     *listenerTickStamps
	streamMu       sync.Mutex
	lastStamp      *tickStamp
	unreliableSend chan []byte
	rawStateSend   chan []byte
	eventualSend   chan eventualStateDatagram
	wake           chan struct{}
	packetScratch  []byte

	closeState atomic.Pointer[sessionCloseState]
	done       chan struct{}
	closeDone  chan struct{}
	closeOnce  sync.Once
	abortOnce  sync.Once

	// eventLane packs the session's server event lane state so off-tick
	// senders never see a torn pair: eventStreamOnlyBit sends datagram-lane
	// events as their stream frame instead, keeping them ordered with the
	// reliable stream while the server waits for a space transition
	// acknowledgement; the low 63 bits hold the session's latest space
	// transition, which tags datagram event records once non-zero.
	eventLane atomic.Uint64

	// eventHolding queues server events in eventHeld instead of sending them
	// while the session may be about to change space; FlushSessionEvents
	// sends them in order. eventHoldMu guards eventHeld and serializes the
	// flush with senders that saw eventHolding set.
	eventHolding atomic.Bool
	eventHoldMu  sync.Mutex
	eventHeld    []heldEvent

	// Cumulative successful writes (for LogReplicationStats deltas).
	wireDatagramOK atomic.Uint64
	streamBatchOK  atomic.Uint64
}

func newSession(id int64, reliable reliableMessageChannel, datagrams datagramChannel, closeTransport func() error) *Session {
	sess := &Session{
		ID:             id,
		Transport:      TransportWebSocket,
		reliable:       reliable,
		datagrams:      datagrams,
		closeTransport: closeTransport,
		streamSend:     make(chan [][]byte, sendBufSize),
		streamCache:    new(streamCache),
		wake:           make(chan struct{}, 1),
		done:           make(chan struct{}),
		closeDone:      make(chan struct{}),
	}
	if datagrams != nil {
		sess.Transport = TransportWebTransport
		sess.unreliableSend = make(chan []byte, sendBufSize)
		sess.rawStateSend = make(chan []byte, sendBufSize)
		sess.eventualSend = make(chan eventualStateDatagram, sendBufSize)
		sess.protocol = newDatagramProtocolState()
	}
	sess.actualTransport = sess.Transport
	return sess
}

// TransportKind returns the physical transport negotiated for the session.
// It is set before OnConnect and stays the same for the session's lifetime.
func (s *Session) TransportKind() Transport {
	if s.actualTransport != "" {
		return s.actualTransport
	}
	return s.Transport
}

type datagramDrainBudget struct {
	freshReliableSendReserve int
	resendBudget             int
}

// newDatagramDrainBudget returns the per-drain resend policy budget.
func newDatagramDrainBudget() datagramDrainBudget {
	return datagramDrainBudget{
		freshReliableSendReserve: datagramFreshReliableSendReserve,
		resendBudget:             datagramResendBudgetPerDrain,
	}
}

// newWebSocketSession wraps a WebSocket connection in the transport-neutral Session API.
func newWebSocketSession(id int64, conn *websocket.Conn) *Session {
	reliable := newWebSocketReliableChannel(conn)
	s := newSession(id, reliable, nil, nil)
	s.closeTransport = func() error {
		return reliable.CloseWith(websocket.StatusNormalClosure, s.requestedCloseReason())
	}
	s.abortTransport = func() {
		_ = conn.CloseNow()
	}
	return s
}

// newWebTransportSession wraps a WebTransport session in the transport-neutral Session API.
func newWebTransportSession(id int64, session *webtransport.Session, stream *webtransport.Stream) *Session {
	s := newSession(
		id,
		newWebTransportReliableChannel(stream),
		newWebTransportDatagramChannel(session),
		nil,
	)
	s.closeTransport = func() error {
		return session.CloseWithError(0, s.requestedCloseReason())
	}
	s.abortTransport = func() {
		_ = session.CloseWithError(0, "server shutdown")
	}
	return s
}

// writePump drains the session's per-lane queues using ack preemption and
// guarded bulk drains. Exits when the done channel is closed, ctx is cancelled, or a write fails.
func (s *Session) writePump(ctx context.Context) {
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() { stopTimer(timer) }()
	defer s.closeNow()
	for {
		if s.isClosing() {
			return
		}
		if err := s.drainOutbound(ctx); err != nil {
			if !s.isExpectedSessionCloseError(err) {
				log.Printf("golem/net: session %d write pump closing reason=%s remote=%q transport=%q error=%v", s.ID, classifySessionError(err), s.RemoteAddr, s.TransportKind(), err)
			}
			return
		}
		if wakeAt, ok := s.nextOutboundWake(time.Now()); ok {
			delay := time.Until(wakeAt)
			if delay <= 0 {
				continue
			}
			if timer == nil {
				timer = time.NewTimer(delay)
			} else {
				resetTimer(timer, delay)
			}
			timerC = timer.C
		} else {
			stopTimer(timer)
			timerC = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-s.wake:
		case <-timerC:
		}
	}
}

func (s *Session) isExpectedSessionCloseError(err error) bool {
	// errEventualStateDatagramStalled is deliberately not treated as expected:
	// a stalled eventual-state lane means the peer stopped acking datagrams,
	// which is a real failure that must be visible in the logs
	// (reason=eventual_state_stalled), not a silent close.
	return s.isClosing() || errors.Is(err, context.Canceled)
}

func stopTimer(timer *time.Timer) {
	if timer == nil {
		return
	}
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

func resetTimer(timer *time.Timer, d time.Duration) {
	stopTimer(timer)
	timer.Reset(d)
}

func (s *Session) drainOutbound(ctx context.Context) error {
	budget := newDatagramDrainBudget()
	deadline := time.Now().Add(maxDatagramDrainDuration)
	for sends := 0; sends < maxDatagramDrainSendsPerWake; sends++ {
		now := time.Now()
		if now.After(deadline) {
			return nil
		}
		sent, err := s.writeOne(ctx, now, &budget)
		if err != nil {
			return err
		}
		if !sent {
			return nil
		}
	}
	return nil
}

func (s *Session) writeOne(ctx context.Context, now time.Time, budget *datagramDrainBudget) (bool, error) {
	if s.protocol != nil {
		s.protocolMu.Lock()
		err := s.protocol.checkOrderedGap(now)
		if err != nil {
			s.protocolMu.Unlock()
			return false, err
		}
		if packet, ok, err := s.protocol.nextAckPacketInto(now, s.packetScratch[:0]); err != nil {
			s.protocolMu.Unlock()
			return false, err
		} else if ok {
			s.protocolMu.Unlock()
			s.packetScratch = packet
			return true, s.writeProtocolDatagram(ctx, packet)
		}
		s.protocolMu.Unlock()
	}
	if payload, ok := s.tryRecvUnreliable(); ok {
		return true, s.writeUnreliable(ctx, payload)
	}
	if payload, ok := s.tryRecvRawState(); ok {
		return true, s.writeRawStateDatagram(ctx, payload)
	}
	if s.protocol != nil {
		packet, ok, err := s.nextEventualStatePacketForWrite(now, s.packetScratch[:0])
		if err != nil {
			return false, err
		}
		if ok {
			s.packetScratch = packet
			return true, s.writeProtocolDatagram(ctx, packet)
		}
	}
	if s.protocol != nil {
		preferFresh := budget != nil && budget.freshReliableSendReserve > 0
		allowResend := budget == nil || budget.resendBudget > 0
		packet, ok, resend, err := s.nextReliablePacketForWrite(now, allowResend, preferFresh, s.packetScratch[:0])
		if err != nil {
			return false, err
		}
		if ok {
			s.packetScratch = packet
			if budget != nil {
				if budget.freshReliableSendReserve > 0 {
					budget.freshReliableSendReserve--
				}
				if resend && budget.resendBudget > 0 {
					budget.resendBudget--
				}
			}
			return true, s.writeProtocolDatagram(ctx, packet)
		}
	}
	if frames, ok := s.tryRecvStream(); ok {
		err := s.writeBatch(ctx, frames)
		// Only the writer releases descriptors. Payloads remain immutable and
		// may be shared by other sessions. Discard unusually large batches.
		s.releaseStream(frames)
		return true, err
	}
	return false, nil
}

func (s *Session) nextOutboundWake(now time.Time) (time.Time, bool) {
	if len(s.streamSend) > 0 {
		return now, true
	}
	if len(s.unreliableSend) > 0 {
		return now, true
	}
	if len(s.rawStateSend) > 0 {
		return now, true
	}
	if len(s.eventualSend) > 0 {
		return now, true
	}
	if s.protocol == nil {
		return time.Time{}, false
	}
	s.protocolMu.Lock()
	defer s.protocolMu.Unlock()
	return s.protocol.nextWakeTime(now)
}

// nextReliablePacketForWrite selects the next reliable ordered/unordered packet,
// preferring fresh sends before retries when a drain still has fresh-reserve left.
func (s *Session) nextReliablePacketForWrite(now time.Time, allowResend bool, preferFresh bool, dst []byte) ([]byte, bool, bool, error) {
	order := [2]bool{allowResend}
	passes := order[:1]
	if preferFresh && allowResend {
		order = [2]bool{false, true}
		passes = order[:]
	}
	for _, passAllowResend := range passes {
		s.protocolMu.Lock()
		packet, ok, resend, err := s.protocol.nextReliablePacketInto(datagramLaneReliableOrdered, now, passAllowResend, dst)
		if err == nil && !ok {
			packet, ok, resend, err = s.protocol.nextReliablePacketInto(datagramLaneReliableUnordered, now, passAllowResend, dst)
		}
		s.protocolMu.Unlock()
		if err != nil || ok {
			return packet, ok, resend, err
		}
	}
	return nil, false, false, nil
}

func (s *Session) nextEventualStatePacketForWrite(now time.Time, dst []byte) ([]byte, bool, error) {
	s.protocolMu.Lock()
	defer s.protocolMu.Unlock()

	for {
		select {
		case msg := <-s.eventualSend:
			if err := s.protocol.enqueueEventualState(msg.token, msg.payload, msg.queuedAt); err != nil {
				return nil, false, err
			}
		default:
			return s.protocol.nextEventualStatePacketInto(now, dst)
		}
	}
}

func (s *Session) tryRecvStream() ([][]byte, bool) {
	select {
	case frames := <-s.streamSend:
		return frames, true
	default:
		return nil, false
	}
}

func (s *Session) tryRecvUnreliable() ([]byte, bool) {
	select {
	case data := <-s.unreliableSend:
		return data, true
	default:
		return nil, false
	}
}

func (s *Session) tryRecvRawState() ([]byte, bool) {
	select {
	case data := <-s.rawStateSend:
		return data, true
	default:
		return nil, false
	}
}

func (s *Session) signalWake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Session) writeProtocolDatagram(ctx context.Context, data []byte) error {
	return s.writeCountedDatagram(ctx, data, ErrReliableDatagramsNotSupported, "protocol datagram write")
}

// writeRawStateDatagram drains one queued state payload directly to WebTransport.
func (s *Session) writeRawStateDatagram(ctx context.Context, data []byte) error {
	return s.writeCountedDatagram(ctx, data, ErrUnreliableNotSupported, "raw state datagram write")
}

// writeBatch drains one queued reliable batch to the active reliable channel.
func (s *Session) writeBatch(ctx context.Context, frames [][]byte) error {
	if len(frames) == 0 {
		return nil
	}
	if err := s.reliable.WriteBatch(ctx, frames); err != nil {
		return fmt.Errorf("stream write: %w", err)
	}
	s.streamBatchOK.Add(1)
	return nil
}

// writeUnreliable drains one queued raw unreliable payload through the datagram protocol.
func (s *Session) writeUnreliable(ctx context.Context, data []byte) error {
	if s.datagrams == nil || s.protocol == nil {
		return ErrUnreliableNotSupported
	}
	s.protocolMu.Lock()
	packet, err := s.protocol.newUnreliablePacketInto(data, s.packetScratch[:0])
	s.protocolMu.Unlock()
	if err != nil {
		log.Printf("golem/net: session %d dropping oversized queued datagram: %v", s.ID, err)
		return err
	}
	s.packetScratch = packet
	return s.writeProtocolDatagram(ctx, packet)
}

// readPump reads reliable messages and protocol datagrams until the transport closes.
func (s *Session) readPump(
	ctx context.Context,
	onMsg func(*Session, []byte),
	onDatagram func(*Session, []byte),
	onReliableUnordered func(*Session, []byte),
	onReliableOrdered func(*Session, []byte),
	onEventualStateFeedback func(*Session, []EventualStateDelivery),
	onSpaceAck func(*Session, uint64),
	onEntityResync func(*Session, int64),
) {
	defer s.closeNow()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var readPumpReason string
	var readPumpErr error
	defer func() {
		if readPumpReason == "" {
			return
		}
		if readPumpErr != nil && s.isExpectedSessionCloseError(readPumpErr) {
			return
		}
		if readPumpErr != nil {
			log.Printf("golem/net: session %d read pump closing reason=%s remote=%q transport=%q error=%v", s.ID, classifySessionError(readPumpErr), s.RemoteAddr, s.TransportKind(), readPumpErr)
			return
		}
		log.Printf("golem/net: session %d read pump closing reason=%q remote=%q transport=%q", s.ID, readPumpReason, s.RemoteAddr, s.TransportKind())
	}()

	var wg sync.WaitGroup
	if s.datagrams != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.datagrams.ReadDatagrams(ctx, func(data []byte) {
				if s.isClosing() {
					return
				}
				deliveries, wake, err := s.handleIncomingDatagram(time.Now(), data)
				feedback := s.drainEventualStateFeedback()
				if wake {
					s.signalWake()
				}
				if err != nil {
					readPumpErr = err
					s.closeNow()
					cancel()
					return
				}
				if len(feedback) > 0 && onEventualStateFeedback != nil {
					onEventualStateFeedback(s, feedback)
				}
				for _, delivery := range deliveries {
					if s.isClosing() {
						return
					}
					switch delivery.lane {
					case datagramLaneUnreliable:
						if onDatagram != nil {
							onDatagram(s, delivery.data)
						}
					case datagramLaneReliableUnordered:
						if onReliableUnordered != nil {
							onReliableUnordered(s, delivery.data)
						}
					case datagramLaneReliableOrdered:
						if onReliableOrdered != nil {
							onReliableOrdered(s, delivery.data)
						}
					case datagramLaneEventualState:
					}
				}
			}); err != nil && !errors.Is(err, context.Canceled) {
				readPumpErr = err
				s.closeNow()
				cancel()
			}
		}()
	}

	_ = s.reliable.ReadMessages(ctx, func(data []byte) {
		if s.isClosing() {
			return
		}
		if isClientCloseControlFrame(data) {
			readPumpReason = "client initiated close"
			s.Close()
			cancel()
			return
		}
		var feedback []EventualStateDelivery
		var wake bool
		var err error
		data, feedback, wake, err = s.handleReliableAckControlFrame(time.Now(), data)
		if wake {
			s.signalWake()
		}
		if err != nil {
			readPumpErr = err
			s.closeNow()
			cancel()
			return
		}
		if len(feedback) > 0 && onEventualStateFeedback != nil {
			onEventualStateFeedback(s, feedback)
		}
		if len(data) == 0 {
			return
		}
		// SpaceAck and EntityResync control frames may arrive alone or as the
		// payload of an ACK control frame.
		transition, isSpaceAck, err := decodeClientSpaceAckControlFrame(data)
		if err != nil {
			readPumpErr = err
			s.closeNow()
			cancel()
			return
		}
		if isSpaceAck {
			if !s.isClosing() && onSpaceAck != nil {
				onSpaceAck(s, transition)
			}
			return
		}
		entityID, isResync, err := decodeClientEntityResyncControlFrame(data)
		if err != nil {
			readPumpErr = err
			s.closeNow()
			cancel()
			return
		}
		if isResync {
			if !s.isClosing() && onEntityResync != nil {
				onEntityResync(s, entityID)
			}
			return
		}
		if !s.isClosing() && onMsg != nil {
			onMsg(s, data)
		}
	})
	cancel()
	s.closeNow()
	wg.Wait()
}

func classifySessionError(err error) string {
	switch {
	case err == nil:
		return "unknown"
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, errEventualStateDatagramStalled):
		return "eventual_state_stalled"
	case errors.Is(err, errReliableDatagramStalled):
		return "reliable_datagram_stalled"
	case errors.Is(err, errReliableOrderedDatagramGap):
		return "reliable_ordered_gap"
	}
	text := err.Error()
	switch {
	case strings.Contains(text, "stream write") || strings.Contains(text, "reliable write"):
		return "stream_write"
	case strings.Contains(text, "stream read") || strings.Contains(text, "reliable read"):
		return "stream_read"
	case strings.Contains(text, "datagram write"):
		return "datagram_write"
	case strings.Contains(text, "datagram read"):
		return "datagram_read"
	case strings.Contains(text, "protocol") || strings.Contains(text, "frame") || strings.Contains(text, "payload"):
		return "protocol_error"
	default:
		return "transport_error"
	}
}

func (s *Session) drainEventualStateFeedback() []EventualStateDelivery {
	if s.protocol == nil {
		return nil
	}
	s.protocolMu.Lock()
	defer s.protocolMu.Unlock()
	return s.protocol.drainEventualFeedback()
}

// handleReliableAckControlFrame applies ACK state piggybacked on a stream frame.
func (s *Session) handleReliableAckControlFrame(now time.Time, data []byte) ([]byte, []EventualStateDelivery, bool, error) {
	payload, ackSeq, ackMask, ok, err := decodeClientReliableAckControlFrame(data)
	if err != nil || !ok || s.protocol == nil {
		return payload, nil, false, err
	}
	s.protocolMu.Lock()
	wake, err := s.protocol.applyPeerAcks(ackSeq, ackMask, now)
	feedback := s.protocol.drainEventualFeedback()
	s.protocolMu.Unlock()
	return payload, feedback, wake, err
}

func (s *Session) handleIncomingDatagram(now time.Time, data []byte) ([]datagramDelivery, bool, error) {
	if s.protocol == nil {
		return []datagramDelivery{{lane: datagramLaneUnreliable, data: append([]byte(nil), data...)}}, false, nil
	}
	s.protocolMu.Lock()
	defer s.protocolMu.Unlock()
	return s.protocol.handleIncoming(now, data)
}

// SupportsUnreliable reports whether the active transport exposes a datagram lane.
func (s *Session) SupportsUnreliable() bool {
	return s.datagrams != nil
}

// SupportsReliableDatagrams reports whether the active transport supports reliable datagram lanes.
func (s *Session) SupportsReliableDatagrams() bool {
	return s.protocol != nil
}

// Send queues a single reliable binary message for delivery. If the session is already
// closing, the message is silently dropped.
func (s *Session) Send(data []byte) {
	s.SendBatch([][]byte{data})
}

// SendBatch queues a reliable batch for delivery on the reliable stream lane.
func (s *Session) SendBatch(frames [][]byte) {
	if len(frames) == 0 {
		return
	}
	var dst [][]byte
	if c := s.streamCache; c != nil && len(frames) <= len(c.frames) && c.busy.CompareAndSwap(false, true) {
		dst = c.frames[:0]
	}
	s.queueStream(append(dst, frames...))
}

// StreamLease tracks outstanding writers of one immutable set of frames.
// Do not copy a lease after use. The owner may recycle the payload only
// after all calls to SendSharedBatch have returned and Busy reports false.
type StreamLease struct{ readers atomic.Int64 }

// Busy reports whether a writer might still read the leased bytes. A
// disconnected session may discard a queued write. Retire busy buffers
// instead of waiting for a release.
func (l *StreamLease) Busy() bool { return l.readers.Load() != 0 }

// SendSharedBatch queues immutable frames while sharing their bytes with
// other sessions. It copies instead when another batch is in flight or a
// tick stamp could replace the leased descriptors.
func (s *Session) SendSharedBatch(frames [][]byte, lease *StreamLease) {
	if len(frames) == 0 {
		return
	}
	c := s.streamCache
	if lease == nil || c == nil || len(frames) > len(c.frames) || (s.tickStamps != nil && s.tickStamps.Load() != nil) || !c.busy.CompareAndSwap(false, true) {
		s.SendBatchCopy(frames)
		return
	}
	lease.readers.Add(1)
	c.lease = lease
	dst := append(c.frames[:0], frames...)
	// Match queueStream's stamp check immediately before enqueue. A new
	// descriptor list must not detach the lease from its release path.
	if s.tickStamps != nil && s.tickStamps.Load() != nil {
		s.releaseStream(dst)
		s.SendBatchCopy(frames)
		return
	}
	if !enqueueOutbound(s, s.streamSend, dst, "reliable batch") {
		s.releaseStream(dst)
	}
}

// SendBatchCopy queues a batch whose bytes the caller may reuse immediately.
// The storage remains private to this connection until writeBatch returns.
func (s *Session) SendBatchCopy(frames [][]byte) {
	if len(frames) == 0 {
		return
	}
	var storage []byte
	var dst [][]byte
	c := s.streamCache
	if c != nil && len(frames) <= len(c.frames) && (s.tickStamps == nil || s.tickStamps.Load() == nil) && c.busy.CompareAndSwap(false, true) {
		dst = c.frames[:len(frames)]
		storage = c.payload[:0]
	} else {
		c = nil
		dst = make([][]byte, len(frames))
	}
	if cap(storage) == 0 {
		total := 0
		for _, frame := range frames {
			total += len(frame)
		}
		storage = make([]byte, 0, max(512, total))
	}
	for i, frame := range frames {
		start := len(storage)
		storage = append(storage, frame...)
		dst[i] = storage[start:len(storage):len(storage)]
	}
	if c != nil && cap(storage) <= 16384 {
		c.payload = storage[:0]
	}
	s.queueStream(dst)
}

// One batch is normally in flight per connection. Busy writers and larger
// batches get independent storage rather than waiting on the tick.
type streamCache struct {
	busy    atomic.Bool
	lease   *StreamLease
	frames  [64][]byte
	payload []byte
}

func (s *Session) releaseStream(frames [][]byte) {
	if c := s.streamCache; c != nil && len(frames) > 0 && &frames[0] == &c.frames[0] {
		clear(frames)
		if c.lease != nil {
			c.lease.readers.Add(-1)
			c.lease = nil
		}
		c.busy.Store(false)
	}
}

// SendUnreliable queues a single lossy datagram for delivery when supported.
func (s *Session) SendUnreliable(data []byte) error {
	if s.datagrams == nil {
		return ErrUnreliableNotSupported
	}
	if len(data) == 0 || s.isClosing() {
		return nil
	}
	if err := validateUnreliableDatagramPayloadSize(data); err != nil {
		return err
	}
	s.queueUnreliable(append([]byte(nil), data...))
	return nil
}

// sendUnreliableState queues one raw state datagram that bypasses the datagram
// reliability protocol entirely.
func (s *Session) sendUnreliableState(data []byte) error {
	cp := append([]byte(nil), data...)
	return s.sendUnreliableStateOwned(cp)
}

func (s *Session) sendUnreliableStateOwned(data []byte) error {
	if s.datagrams == nil {
		return ErrUnreliableNotSupported
	}
	if len(data) == 0 || s.isClosing() {
		return nil
	}
	if err := validateDatagramSize(data); err != nil {
		return err
	}
	s.queueRawState(data)
	return nil
}

// SendReliableUnordered queues one reliable unordered datagram when supported.
func (s *Session) SendReliableUnordered(data []byte) error {
	return s.queueReliable(datagramLaneReliableUnordered, data)
}

// SendReliableOrdered queues one reliable ordered datagram when supported.
func (s *Session) SendReliableOrdered(data []byte) error {
	return s.queueReliable(datagramLaneReliableOrdered, data)
}

// SendEventualState queues one state datagram payload that reports ACK/loss by token.
func (s *Session) SendEventualState(token uint64, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	cp := append([]byte(nil), data...)
	return s.sendEventualStateOwned(token, cp)
}

func (s *Session) sendEventualStateOwned(token uint64, data []byte) error {
	if s.protocol == nil {
		return ErrReliableDatagramsNotSupported
	}
	if len(data) == 0 || s.isClosing() {
		return nil
	}
	if err := validateEventualStateDatagramPayloadSize(data); err != nil {
		return err
	}
	s.queueEventualState(eventualStateDatagram{
		token:    token,
		payload:  data,
		queuedAt: time.Now(),
	})
	return nil
}

func (s *Session) queueReliable(lane datagramLane, data []byte) error {
	if s.protocol == nil {
		return ErrReliableDatagramsNotSupported
	}
	if len(data) == 0 || s.isClosing() {
		return nil
	}
	s.protocolMu.Lock()
	err := s.protocol.enqueueReliable(lane, data, time.Now())
	s.protocolMu.Unlock()
	if err != nil {
		if !s.closeOnQueueFailure(laneName(lane)+" datagram", -1) {
			return nil
		}
		return err
	}
	s.signalWake()
	return nil
}

func (s *Session) queueStream(frames [][]byte) {
	if s.tickStamps == nil || s.tickStamps.Load() == nil {
		enqueueOutbound(s, s.streamSend, frames, "reliable batch")
		return
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	stamped := s.stampLocked(s.tickStamps.Load(), frames)
	if len(stamped) != len(frames) {
		// A stamp can be enabled between borrowing storage and enqueuing.
		// The replacement descriptors still point into the old payload.
		if c := s.streamCache; c != nil && len(frames) > 0 && &frames[0] == &c.frames[0] {
			c.payload = nil
		}
		s.releaseStream(frames)
	}
	enqueueOutbound(s, s.streamSend, stamped, "reliable batch")
}

func (s *Session) queueUnreliable(data []byte) {
	enqueueOutbound(s, s.unreliableSend, data, "unreliable datagram")
}

func (s *Session) queueRawState(data []byte) {
	enqueueOutbound(s, s.rawStateSend, data, "raw state datagram")
}

func (s *Session) queueEventualState(msg eventualStateDatagram) {
	enqueueOutbound(s, s.eventualSend, msg, "eventual state datagram")
}

func laneName(lane datagramLane) string {
	switch lane {
	case datagramLaneReliableOrdered:
		return "reliable-ordered"
	case datagramLaneReliableUnordered:
		return "reliable-unordered"
	case datagramLaneUnreliable:
		return "unreliable"
	case datagramLaneEventualState:
		return "eventual-state"
	default:
		return fmt.Sprintf("lane-%d", lane)
	}
}

// Close terminates the session transport and unblocks any waiting writePump.
// Exported so generated routers and custom middleware can reject bad clients.
// The close handshake uses StatusNormalClosure with an empty reason so JS
// clients observe wasClean and do not auto-reconnect.
func (s *Session) Close() {
	s.CloseWithReason("")
}

// CloseWithReason is Close with a transport close reason string (WebSocket
// close reason / WebTransport error message). It waits for the transport close
// handshake. Reason should be short ASCII (WebSocket limits reasons to 123
// bytes). Empty reason is allowed. The first close request wins.
func (s *Session) CloseWithReason(reason string) {
	if !s.beginClose(reason) {
		return
	}
	s.closeNow()
}

// RequestCloseWithReason marks the session closing immediately, drops later
// traffic, and performs the clean transport close handshake asynchronously.
// It never waits for transport I/O. The first close request wins and retains
// its reason for the WebSocket or WebTransport close handshake.
func (s *Session) RequestCloseWithReason(reason string) {
	if !s.beginClose(reason) {
		return
	}
	go s.closeNow()
}

func (s *Session) beginClose(reason string) bool {
	if !s.closeState.CompareAndSwap(nil, &sessionCloseState{reason: reason}) {
		return false
	}
	if s.done != nil {
		close(s.done)
	}
	return true
}

// IsClosing reports whether this session has accepted a close request. It
// becomes true synchronously before a blocking or asynchronous transport close
// starts and never becomes false, so delayed work can avoid attaching state to
// a session whose OnDisconnect callback has not run yet.
func (s *Session) IsClosing() bool {
	return s.closeState.Load() != nil
}

func (s *Session) isClosing() bool {
	return s.IsClosing()
}

func (s *Session) requestedCloseReason() string {
	state := s.closeState.Load()
	if state == nil {
		return ""
	}
	return state.reason
}

// shutdown signals writePump to exit. Called from Listener.removeSession
// after the session is deleted from the session map.
func (s *Session) shutdown() {
	s.beginClose("")
}

func (s *Session) closeNow() {
	s.beginClose("")
	s.closeOnce.Do(func() {
		defer close(s.closeDone)
		if s.closeTransport != nil {
			_ = s.closeTransport()
		}
	})
}

func (s *Session) waitClosed() {
	<-s.closeDone
}

func (s *Session) abortClose() {
	if s.abortTransport == nil {
		return
	}
	s.abortOnce.Do(s.abortTransport)
}

func (s *Session) writeCountedDatagram(ctx context.Context, data []byte, unsupported error, operation string) error {
	if s.datagrams == nil {
		return unsupported
	}
	if err := s.datagrams.WriteDatagram(ctx, data); err != nil {
		return fmt.Errorf("%s: %w", operation, err)
	}
	s.wireDatagramOK.Add(1)
	return nil
}

func enqueueOutbound[T any](s *Session, queue chan T, value T, label string) bool {
	if s.isClosing() {
		return false
	}
	select {
	case queue <- value:
		s.signalWake()
		return true
	default:
		s.closeOnQueueFailure(label, len(queue))
		return false
	}
}

// closeOnQueueFailure returns whether this failure won the first close request.
// A negative depth denotes a protocol queue, which has its own diagnostic.
func (s *Session) closeOnQueueFailure(label string, depth int) bool {
	if !s.beginClose("") {
		return false
	}
	if depth >= 0 {
		log.Printf("golem/net: session %d send buffer overflow while queueing %s (buffer=%d); closing slow session", s.ID, label, depth)
	} else {
		log.Printf("golem/net: session %d send buffer overflow while queueing %s; closing slow session", s.ID, label)
	}
	go s.closeNow()
	return true
}
