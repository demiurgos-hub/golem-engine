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
	"github.com/demiurgos-hub/webtransport-go"
)

const sendBufSize = 512

type sessionCloseState struct {
	reason string
}

// Session represents a single connected client on the active integrated transport.
type Session struct {
	// Keep scheduling state beside the queue lock for idle-to-ready sends.
	ID          int64
	writer      atomic.Pointer[sessionWriter]
	writerState atomic.Uint32
	streamQ     streamQueue
	eventualQ   eventualQueue
	wake        chan struct{}

	Data       any    // game-specific state; set from OnUpgrade return value before OnConnect fires
	RemoteAddr string // client address from the upgrade request; set before OnConnect
	// Transport reports the physical transport selected before OnConnect.
	// Changing it does not alter runtime routing or transport capabilities.
	Transport Transport

	closeState atomic.Pointer[sessionCloseState]
	tickStamps *listenerTickStamps
	streamPump streamPumpScratch

	movement        bool // immutable after admission
	actualTransport Transport
	reliable        reliableMessageChannel
	datagrams       datagramChannel
	protocol        *datagramProtocolState
	protocolMu      sync.Mutex
	closeTransport  func() error
	abortTransport  func()
	streamMu        sync.Mutex
	lastStamp       *tickStamp
	unreliableSend  chan []byte
	rawStateSend    chan []byte
	packetScratch   []byte

	done      chan struct{}
	closeDone chan struct{}
	closeOnce sync.Once
	abortOnce sync.Once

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
	wireDatagramOK  atomic.Uint64
	streamBatchOK   atomic.Uint64
	commandLogAfter atomic.Int64
}

// LogCommandError logs at most one command failure per second for this
// connection, across all input lanes and Worker changes.
func (s *Session) LogCommandError(err error) {
	if err == nil {
		return
	}
	now := time.Now().UnixNano()
	next := s.commandLogAfter.Load()
	if now >= next && s.commandLogAfter.CompareAndSwap(next, now+int64(time.Second)) {
		log.Printf("golem: player command from session %d: %v", s.ID, err)
	}
}

func newSession(id int64, reliable reliableMessageChannel, datagrams datagramChannel, closeTransport func() error) *Session {
	sess := &Session{
		ID:             id,
		Transport:      TransportWebSocket,
		reliable:       reliable,
		datagrams:      datagrams,
		closeTransport: closeTransport,
		wake:           make(chan struct{}, 1),
		done:           make(chan struct{}),
		closeDone:      make(chan struct{}),
	}
	if datagrams != nil {
		sess.Transport = TransportWebTransport
		sess.unreliableSend = make(chan []byte, sendBufSize)
		sess.rawStateSend = make(chan []byte, sendBufSize)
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

// writePump runs an isolated writer for a standalone session.
func (s *Session) writePump(ctx context.Context) {
	var g writeGroup
	g.serve(ctx, s)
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
	_, _, _, err := s.drainOutboundWithWake(ctx)
	return err
}

func (s *Session) drainOutboundWithWake(ctx context.Context) (time.Time, bool, time.Time, error) {
	budget := newDatagramDrainBudget()
	now := time.Now()
	deadline := now.Add(maxDatagramDrainDuration)
	for sends := 0; sends < maxDatagramDrainSendsPerWake; sends++ {
		if sends > 0 {
			now = time.Now()
			if now.After(deadline) {
				wakeAt, hasWake := s.nextOutboundWake(now)
				return wakeAt, hasWake, now, nil
			}
		}
		sent, wakeAt, hasWake, err := s.writeOneOrWake(ctx, now, &budget)
		if err != nil {
			return time.Time{}, false, now, err
		}
		if !sent {
			return wakeAt, hasWake, now, nil
		}
	}
	now = time.Now()
	wakeAt, hasWake := s.nextOutboundWake(now)
	return wakeAt, hasWake, now, nil
}

func (s *Session) writeOne(ctx context.Context, now time.Time, budget *datagramDrainBudget) (bool, error) {
	sent, _, _, err := s.writeOneOrWake(ctx, now, budget)
	return sent, err
}

func (s *Session) writeOneOrWake(ctx context.Context, now time.Time, budget *datagramDrainBudget) (bool, time.Time, bool, error) {
	if s.protocol != nil {
		s.protocolMu.Lock()
		if err := s.protocol.checkOrderedGap(now); err != nil {
			s.protocolMu.Unlock()
			return false, time.Time{}, false, err
		}
		if packet, ok, err := s.protocol.nextAckPacketInto(now, s.packetScratch[:0]); err != nil {
			s.protocolMu.Unlock()
			return false, time.Time{}, false, err
		} else if ok {
			s.protocolMu.Unlock()
			s.packetScratch = packet
			return true, time.Time{}, false, s.writeProtocolDatagram(ctx, packet)
		}
		if len(s.unreliableSend) > 0 || len(s.rawStateSend) > 0 {
			s.protocolMu.Unlock()
			if payload, ok := s.tryRecvUnreliable(); ok {
				return true, time.Time{}, false, s.writeUnreliable(ctx, payload)
			}
			if payload, ok := s.tryRecvRawState(); ok {
				return true, time.Time{}, false, s.writeRawStateDatagram(ctx, payload)
			}
			s.protocolMu.Lock()
		}
		if len(s.protocol.inFlightEventual) > datagramEventualStatePendingLimit {
			s.protocolMu.Unlock()
			return false, time.Time{}, false, errEventualStateDatagramStalled
		}
		if item, ok := s.eventualQ.pop(); ok {
			packet, err := s.protocol.encodeEventualItemInto(item, now, s.packetScratch[:0])
			s.protocolMu.Unlock()
			if item.owner != nil {
				item.owner.Release()
			}
			if err != nil {
				return false, time.Time{}, false, err
			}
			s.packetScratch = packet
			return true, time.Time{}, false, s.writeProtocolDatagram(ctx, packet)
		} else if err := s.protocol.checkEventualStateExpiry(now); err != nil {
			s.protocolMu.Unlock()
			return false, time.Time{}, false, err
		}
		if len(s.protocol.pendingOrdered) > 0 || len(s.protocol.pendingUnordered) > 0 {
			preferFresh := budget != nil && budget.freshReliableSendReserve > 0
			allowResend := budget == nil || budget.resendBudget > 0
			passAllowResend := allowResend && !preferFresh
			for {
				packet, ok, resend, err := s.protocol.nextReliablePacketInto(datagramLaneReliableOrdered, now, passAllowResend, s.packetScratch[:0])
				if err == nil && !ok {
					packet, ok, resend, err = s.protocol.nextReliablePacketInto(datagramLaneReliableUnordered, now, passAllowResend, s.packetScratch[:0])
				}
				if err != nil {
					s.protocolMu.Unlock()
					return false, time.Time{}, false, err
				}
				if ok {
					s.protocolMu.Unlock()
					s.packetScratch = packet
					if budget != nil {
						if budget.freshReliableSendReserve > 0 {
							budget.freshReliableSendReserve--
						}
						if resend && budget.resendBudget > 0 {
							budget.resendBudget--
						}
					}
					return true, time.Time{}, false, s.writeProtocolDatagram(ctx, packet)
				}
				if passAllowResend || !allowResend {
					break
				}
				passAllowResend = true
			}
		}
		if s.streamQ.len() == 0 && len(s.unreliableSend) == 0 && len(s.rawStateSend) == 0 && s.eventualQ.len() == 0 {
			wakeAt, hasWake := s.protocol.nextWakeTime(now)
			s.protocolMu.Unlock()
			return false, wakeAt, hasWake, nil
		}
		s.protocolMu.Unlock()
	} else {
		if payload, ok := s.tryRecvUnreliable(); ok {
			return true, time.Time{}, false, s.writeUnreliable(ctx, payload)
		}
		if payload, ok := s.tryRecvRawState(); ok {
			return true, time.Time{}, false, s.writeRawStateDatagram(ctx, payload)
		}
	}
	if frames, owner, ok := s.streamQ.popForPump(&s.streamPump); ok {
		err := s.writeBatch(ctx, frames)
		s.streamQ.finishPump(&s.streamPump, owner)
		return true, time.Time{}, false, err
	}
	wakeAt, hasWake := s.nextOutboundWake(now)
	return false, wakeAt, hasWake, nil
}

func (s *Session) nextOutboundWake(now time.Time) (time.Time, bool) {
	if s.streamQ.len() > 0 {
		return now, true
	}
	if len(s.unreliableSend) > 0 {
		return now, true
	}
	if len(s.rawStateSend) > 0 {
		return now, true
	}
	if s.eventualQ.len() > 0 {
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
	// Try fresh packets first when a reserve remains. A second pass
	// is only needed if this call is also allowed to retransmit.
	passAllowResend := allowResend && !preferFresh
	for {
		s.protocolMu.Lock()
		packet, ok, resend, err := s.protocol.nextReliablePacketInto(datagramLaneReliableOrdered, now, passAllowResend, dst)
		if err == nil && !ok {
			packet, ok, resend, err = s.protocol.nextReliablePacketInto(datagramLaneReliableUnordered, now, passAllowResend, dst)
		}
		s.protocolMu.Unlock()
		if err != nil || ok {
			return packet, ok, resend, err
		}
		if passAllowResend || !allowResend {
			return nil, false, false, nil
		}
		passAllowResend = true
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
	if w := s.writer.Load(); w != nil {
		if s.claimWriter() {
			w.group.enqueue([]*sessionWriter{w})
		}
		return
	}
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
			var deliveriesScratch []datagramDelivery
			var feedbackScratch []EventualStateDelivery
			if err := s.datagrams.ReadDatagrams(ctx, func(data []byte) {
				if s.isClosing() {
					return
				}
				var wake bool
				var err error
				deliveriesScratch, feedbackScratch, wake, err = s.handleIncomingDatagramInto(time.Now(), data, deliveriesScratch[:0], feedbackScratch[:0])
				if wake {
					s.signalWake()
				}
				if err != nil {
					readPumpErr = err
					s.closeNow()
					cancel()
					return
				}
				if len(feedbackScratch) > 0 && onEventualStateFeedback != nil {
					onEventualStateFeedback(s, feedbackScratch)
				}
				for _, delivery := range deliveriesScratch {
					if s.isClosing() {
						break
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
				if len(deliveriesScratch) > 0 {
					clear(deliveriesScratch)
				}
			}); err != nil && !errors.Is(err, context.Canceled) {
				readPumpErr = err
				s.closeNow()
				cancel()
			}
		}()
	}

	var streamFeedbackScratch []EventualStateDelivery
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
		var wake bool
		var err error
		data, streamFeedbackScratch, wake, err = s.handleReliableAckControlFrameInto(time.Now(), data, streamFeedbackScratch[:0])
		if wake {
			s.signalWake()
		}
		if err != nil {
			readPumpErr = err
			s.closeNow()
			cancel()
			return
		}
		if len(streamFeedbackScratch) > 0 && onEventualStateFeedback != nil {
			onEventualStateFeedback(s, streamFeedbackScratch)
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

// handleReliableAckControlFrame applies ACK state piggybacked on a stream frame.
func (s *Session) handleReliableAckControlFrame(now time.Time, data []byte) ([]byte, []EventualStateDelivery, bool, error) {
	return s.handleReliableAckControlFrameInto(now, data, nil)
}

func (s *Session) handleReliableAckControlFrameInto(now time.Time, data []byte, feedbackDst []EventualStateDelivery) ([]byte, []EventualStateDelivery, bool, error) {
	payload, ackSeq, ackMask, ok, err := decodeClientReliableAckControlFrame(data)
	if err != nil || !ok || s.protocol == nil {
		return payload, feedbackDst[:0], false, err
	}
	s.protocolMu.Lock()
	wake, err := s.protocol.applyPeerAcks(ackSeq, ackMask, now)
	feedback := s.protocol.drainEventualFeedbackInto(feedbackDst)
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

func (s *Session) handleIncomingDatagramInto(now time.Time, data []byte, deliveriesDst []datagramDelivery, feedbackDst []EventualStateDelivery) ([]datagramDelivery, []EventualStateDelivery, bool, error) {
	if s.protocol == nil {
		deliveriesDst = append(deliveriesDst[:0], datagramDelivery{lane: datagramLaneUnreliable, data: append([]byte(nil), data...)})
		return deliveriesDst, feedbackDst[:0], false, nil
	}
	s.protocolMu.Lock()
	deliveries, wake, err := s.protocol.handleIncomingInto(now, data, deliveriesDst)
	feedback := s.protocol.drainEventualFeedbackInto(feedbackDst)
	s.protocolMu.Unlock()
	return deliveries, feedback, wake, err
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
	var single [1][]byte
	single[0] = data
	s.queueStreamWithOwner(single[:], nil)
}

// SendBatch queues a reliable batch for delivery on the reliable stream lane.
// The caller retains ownership of the outer frames slice and may reuse it
// immediately after this call returns.
func (s *Session) SendBatch(frames [][]byte) {
	if len(frames) == 0 {
		return
	}
	s.queueStreamWithOwner(frames, nil)
}

// SendBatchOwned validates and queues pre-wrapped frames for delivery on the
// reliable stream lane, releasing owner once the transport finishes writing
// the batch (or immediately if validation fails or admission is refused).
// A closed or overflowing queue returns ErrSessionNotFound.
func (s *Session) SendBatchOwned(frames [][]byte, owner Releaser) error {
	if len(frames) == 0 {
		if owner != nil {
			owner.Release()
		}
		return nil
	}
	if s.isClosing() {
		if owner != nil {
			owner.Release()
		}
		return fmt.Errorf("%w: %d", ErrSessionNotFound, s.ID)
	}
	if err := validateReliableMessageSizes(frames); err != nil {
		if owner != nil {
			owner.Release()
		}
		return err
	}
	if !s.queueStreamWithWakes(frames, owner, nil) {
		return fmt.Errorf("%w: %d", ErrSessionNotFound, s.ID)
	}
	return nil
}

// SendBatchOwnedPrevalidated queues already-size-validated pre-wrapped frames
// on the reliable stream lane, releasing owner once written or discarded.
// A closed or overflowing queue returns ErrSessionNotFound.
func (s *Session) SendBatchOwnedPrevalidated(frames [][]byte, owner Releaser) error {
	return (*StreamWakes)(nil).SendBatchOwnedPrevalidated(s, frames, owner)
}

// SendBatchOwnedPrevalidated queues a validated batch using the same ownership
// rules as Session.SendBatchOwnedPrevalidated. Flush even on early return.
func (b *StreamWakes) SendBatchOwnedPrevalidated(s *Session, frames [][]byte, owner Releaser) error {
	if len(frames) == 0 {
		if owner != nil {
			owner.Release()
		}
		return nil
	}
	if !s.queueStreamWithWakes(frames, owner, b) {
		return fmt.Errorf("%w: %d", ErrSessionNotFound, s.ID)
	}
	return nil
}

// SendSlabBatchPrevalidated queues caller-owned pointer-free slab frame
// descriptors on the reliable stream lane without copying frames, releasing
// owner once written or discarded. Both slab and frames must remain immutable
// until owner.Release runs (or indefinitely when owner is nil). When
// checkStamp is false the caller guarantees tick stamping is disabled.
// A closed or overflowing queue returns ErrSessionNotFound.
func (b *StreamWakes) SendSlabBatchPrevalidated(s *Session, slab []byte, frames []SlabFrame, owner Releaser, checkStamp bool) error {
	if len(frames) == 0 {
		if owner != nil {
			owner.Release()
		}
		return nil
	}
	if !checkStamp || s.tickStamps == nil || s.tickStamps.Load() == nil {
		ok, closed, wasEmpty := s.streamQ.pushSlab(slab, frames, nil, owner)
		if !ok {
			if owner != nil {
				owner.Release()
			}
			if !closed {
				s.closeOnQueueFailure("reliable batch", sendBufSize)
			}
			return fmt.Errorf("%w: %d", ErrSessionNotFound, s.ID)
		}
		if wasEmpty {
			b.add(s)
		}
		return nil
	}
	s.streamMu.Lock()
	prepend := s.takeStampLocked()
	ok, closed, wasEmpty := s.streamQ.pushSlab(slab, frames, prepend, owner)
	s.streamMu.Unlock()
	if !ok {
		if owner != nil {
			owner.Release()
		}
		if !closed {
			s.closeOnQueueFailure("reliable batch", sendBufSize)
		}
		return fmt.Errorf("%w: %d", ErrSessionNotFound, s.ID)
	}
	if wasEmpty {
		b.add(s)
	}
	return nil
}

// SendEventualSlabPrevalidated queues caller-owned pointer-free slab frame
// descriptors on the eventual-state datagram lane without copying frame bytes,
// releasing owner once the packet is encoded or discarded on close/overflow.
// The caller guarantees total encoded bytes fit the eventual-state datagram
// payload budget and that slab and frames remain immutable until owner.Release.
// Empty batches are skipped. A closing or overflowing queue rejects a nonempty
// batch with ErrSessionNotFound. Rejected and skipped owners are released here.
func (b *StreamWakes) SendEventualSlabPrevalidated(s *Session, token uint64, slab []byte, frames []SlabFrame, owner Releaser, now time.Time) error {
	accepted, err := s.queueEventualSlab(token, slab, frames, owner, now, b, 0)
	if !accepted && owner != nil {
		owner.Release()
	}
	return err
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
	ok, closed, wasEmpty := s.eventualQ.pushOwned(token, data, time.Now())
	if !ok {
		if !closed {
			s.closeOnQueueFailure("eventual state datagram", sendBufSize)
		}
		return nil
	}
	if wasEmpty {
		s.signalWake()
	}
	return nil
}

// Accepted batches transfer ownership to the queue. Otherwise the caller must
// release the owner after dropping any listener lock.
func (s *Session) queueEventualSlab(token uint64, slab []byte, frames []SlabFrame, owner Releaser, now time.Time, wakes *StreamWakes, batch uint64) (bool, error) {
	if s.protocol == nil {
		return false, ErrReliableDatagramsNotSupported
	}
	if len(frames) == 0 {
		return false, nil
	}
	if s.isClosing() {
		return false, ErrSessionNotFound
	}
	ok, closed, wasEmpty := s.eventualQ.pushSlab(token, slab, frames, owner, now, batch, s.movement)
	if !ok {
		if !closed {
			s.closeOnQueueFailure("eventual state datagram", sendBufSize)
		}
		return false, ErrSessionNotFound
	}
	if wasEmpty {
		wakes.add(s) // nil wakes signals the writer immediately
	}
	return true, nil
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
	s.queueStreamWithOwner(frames, nil)
}

func (s *Session) queueStreamWithOwner(frames [][]byte, owner Releaser) {
	s.queueStreamWithWakes(frames, owner, nil)
}

func (s *Session) queueStreamWithWakes(frames [][]byte, owner Releaser, wakes *StreamWakes) bool {
	if s.isClosing() {
		if owner != nil {
			owner.Release()
		}
		return false
	}
	if s.tickStamps == nil || s.tickStamps.Load() == nil {
		ok, closed, wasEmpty := s.streamQ.push(frames, nil, owner)
		if !ok {
			if owner != nil {
				owner.Release()
			}
			if !closed {
				s.closeOnQueueFailure("reliable batch", sendBufSize)
			}
			return false
		}
		if wasEmpty {
			wakes.add(s)
		}
		return true
	}
	s.streamMu.Lock()
	prepend := s.takeStampLocked()
	ok, closed, wasEmpty := s.streamQ.push(frames, prepend, owner)
	s.streamMu.Unlock()
	if !ok {
		if owner != nil {
			owner.Release()
		}
		if !closed {
			s.closeOnQueueFailure("reliable batch", sendBufSize)
		}
		return false
	}
	if wasEmpty {
		wakes.add(s)
	}
	return true
}

func (s *Session) queueStreamCopy(data []byte, wakes *StreamWakes) {
	if s.isClosing() {
		return
	}
	if s.tickStamps == nil || s.tickStamps.Load() == nil {
		ok, closed, wasEmpty := s.streamQ.pushCopy(data, nil)
		if !ok {
			if !closed {
				s.closeOnQueueFailure("reliable batch", sendBufSize)
			}
			return
		}
		if wasEmpty {
			wakes.add(s)
		}
		return
	}
	s.streamMu.Lock()
	prepend := s.takeStampLocked()
	ok, closed, wasEmpty := s.streamQ.pushCopy(data, prepend)
	s.streamMu.Unlock()
	if !ok {
		if !closed {
			s.closeOnQueueFailure("reliable batch", sendBufSize)
		}
		return
	}
	if wasEmpty {
		wakes.add(s)
	}
}

func (s *Session) queueUnreliable(data []byte) {
	enqueueOutbound(s, s.unreliableSend, data, "unreliable datagram")
}

func (s *Session) queueRawState(data []byte) {
	enqueueOutbound(s, s.rawStateSend, data, "raw state datagram")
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
	s.streamQ.markClosed()
	s.eventualQ.markClosed()
	if s.done != nil {
		close(s.done)
	}
	s.signalWake()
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
	s.streamQ.closeAndDrain()
	s.eventualQ.closeAndDrain()
}

func (s *Session) closeNow() {
	// Each queue detaches its owners only once. Release them outside closeOnce
	// so a release callback can request listener shutdown without reentering it.
	s.shutdown()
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

func enqueueOutbound[T any](s *Session, queue chan T, value T, label string) {
	if s.isClosing() {
		return
	}
	select {
	case queue <- value:
		s.signalWake()
	default:
		s.closeOnQueueFailure(label, len(queue))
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
