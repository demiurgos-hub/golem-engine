package net

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/quic-go"
	"github.com/demiurgos-hub/quic-go/http3"
	"github.com/demiurgos-hub/webtransport-go"
)

func TestWebTransportSocketStatsDuringShutdown(t *testing.T) {
	listener := NewListener(registry.NewRegistry(), Config{
		Transport: TransportWebTransport, Addr: "127.0.0.1:0",
		DevSelfSignedCert: true, WebTransportSocketCount: 1,
	})
	connected := make(chan int64, 1)
	disconnected := make(chan int, 1)
	listener.OnConnect(func(s *Session) { connected <- s.ID })
	listener.OnDisconnect(func(*Session) { disconnected <- len(listener.WebTransportSocketStats()) })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- listener.ListenAndServe(ctx) }()
	if err := listener.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	connectTestSession(t, "https://"+listener.boundAddr.Load().(string)+listener.config.Path, connected)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("listener shutdown timed out")
	}
	select {
	case count := <-disconnected:
		if count != 1 {
			t.Fatalf("socket count during OnDisconnect = %d, want 1", count)
		}
	default:
		t.Fatal("listener returned before OnDisconnect")
	}
	if stats := listener.WebTransportSocketStats(); stats != nil {
		t.Fatalf("socket stats after shutdown = %v, want nil", stats)
	}
}

func decodeReliableBatchPayload(t *testing.T, payload []byte) [][]byte {
	t.Helper()
	rd := bytes.NewReader(payload)
	var frames [][]byte
	for rd.Len() > 0 {
		frame, err := readReliableFrame(rd)
		if err != nil {
			t.Fatalf("readReliableFrame: %v", err)
		}
		frames = append(frames, frame)
	}
	return frames
}

// webTransportTestEntity is a minimal registry entity used by WT listener tests.
type webTransportTestEntity struct {
	id    int64
	state []byte
}

func (e *webTransportTestEntity) EntityID() int64              { return e.id }
func (e *webTransportTestEntity) TypeName() string             { return "TestEntity" }
func (e *webTransportTestEntity) Position() (float32, float32) { return 0, 0 }
func (e *webTransportTestEntity) IsGlobal() bool               { return false }
func (e *webTransportTestEntity) FlushUpdate() ([]byte, error) { return nil, nil }
func (e *webTransportTestEntity) FullUpdate() ([]byte, error)  { return e.state, nil }

// startTestWebTransportListener starts a WT listener on an ephemeral UDP port.
func startTestWebTransportListener(t *testing.T, listener *Listener) string {
	t.Helper()

	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}

	h3 := &http3.Server{Handler: listener.newServeMux()}
	server := listener.WebTransportServer(h3)

	certificate, _, cleanupCert, err := prepareWebTransportTLS(Config{
		Addr:              packetConn.LocalAddr().String(),
		DevSelfSignedCert: true,
	})
	if err != nil {
		_ = packetConn.Close()
		t.Fatalf("prepareWebTransportTLS: %v", err)
	}
	h3.TLSConfig = newWebTransportServerTLSConfig(certificate)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(packetConn)
	}()

	t.Cleanup(func() {
		cleanupCert()
		defer server.Close()
		_ = packetConn.Close()

		select {
		case err := <-serveErr:
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) {
				t.Fatalf("Serve: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for WebTransport test server shutdown")
		}
	})

	return "https://" + packetConn.LocalAddr().String() + listener.config.Path
}

func TestListenerWebTransportGoClientMustPrimeOpenedStream(t *testing.T) {
	listener := NewListener(registry.NewRegistry(), Config{Transport: TransportWebTransport})
	listener.SetWorldSnapshotFunc(func() ([][]byte, error) {
		return [][]byte{[]byte("world-snapshot")}, nil
	})

	transportURL := startTestWebTransportListener(t, listener)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // Test-only local self-signed certificate.
	}
	_, wtSession, err := dialer.Dial(ctx, transportURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer wtSession.CloseWithError(0, "")

	stream, err := wtSession.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	if err := stream.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	defer stream.SetReadDeadline(time.Time{})

	if _, err := readReliableFrame(stream); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read without priming error = %v, want deadline exceeded", err)
	}
}

func TestListenerWebTransportPrimedClientReceivesSnapshotBeforeOnConnectSend(t *testing.T) {
	reg := registry.NewRegistry()
	if err := reg.Add(&webTransportTestEntity{id: 7, state: []byte("entity-snapshot")}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	listener := NewListener(reg, Config{Transport: TransportWebTransport})
	listener.SetWorldSnapshotFunc(func() ([][]byte, error) {
		return [][]byte{[]byte("world-snapshot")}, nil
	})

	onConnectErr := make(chan error, 1)
	listener.OnConnect(func(sess *Session) {
		onConnectErr <- listener.Send(sess.ID, []byte("on-connect"))
	})

	transportURL := startTestWebTransportListener(t, listener)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // Test-only local self-signed certificate.
	}
	_, wtSession, err := dialer.Dial(ctx, transportURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer wtSession.CloseWithError(0, "")

	stream, err := wtSession.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	if _, err := stream.Write(nil); err != nil {
		t.Fatalf("prime reliable stream: %v", err)
	}
	if err := stream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	defer stream.SetReadDeadline(time.Time{})

	gotWorld, err := readReliableFrame(stream)
	if err != nil {
		t.Fatalf("read world snapshot: %v", err)
	}
	gotEntity, err := readReliableFrame(stream)
	if err != nil {
		t.Fatalf("read entity snapshot: %v", err)
	}
	gotOnConnect, err := readReliableFrame(stream)
	if err != nil {
		t.Fatalf("read on-connect frame: %v", err)
	}

	if !bytes.Equal(gotWorld, []byte("world-snapshot")) {
		t.Fatalf("world snapshot = %q, want %q", gotWorld, []byte("world-snapshot"))
	}
	if !bytes.Equal(gotEntity, []byte("entity-snapshot")) {
		t.Fatalf("entity snapshot = %q, want %q", gotEntity, []byte("entity-snapshot"))
	}
	if !bytes.Equal(gotOnConnect, []byte("on-connect")) {
		t.Fatalf("on-connect frame = %q, want %q", gotOnConnect, []byte("on-connect"))
	}

	select {
	case err := <-onConnectErr:
		if err != nil {
			t.Fatalf("OnConnect send: %v", err)
		}
	default:
		t.Fatal("OnConnect was not called")
	}
}

func TestListenerWebTransportSendBatchDeliversFramesInOrder(t *testing.T) {
	listener := NewListener(registry.NewRegistry(), Config{Transport: TransportWebTransport})

	onConnectErr := make(chan error, 1)
	listener.OnConnect(func(sess *Session) {
		onConnectErr <- listener.SendBatch(sess.ID, [][]byte{
			[]byte("frame-one"),
			[]byte("frame-two"),
			[]byte("frame-three"),
		})
	})

	transportURL := startTestWebTransportListener(t, listener)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // Test-only local self-signed certificate.
	}
	_, wtSession, err := dialer.Dial(ctx, transportURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer wtSession.CloseWithError(0, "")

	stream, err := wtSession.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	if _, err := stream.Write(nil); err != nil {
		t.Fatalf("prime reliable stream: %v", err)
	}
	if err := stream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	defer stream.SetReadDeadline(time.Time{})

	for i, want := range [][]byte{
		[]byte("frame-one"),
		[]byte("frame-two"),
		[]byte("frame-three"),
	} {
		got, err := readReliableFrame(stream)
		if err != nil {
			t.Fatalf("readReliableFrame %d: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("frame %d = %q, want %q", i, got, want)
		}
	}

	select {
	case err := <-onConnectErr:
		if err != nil {
			t.Fatalf("OnConnect SendBatch: %v", err)
		}
	default:
		t.Fatal("OnConnect was not called")
	}
}

func TestListenerWebTransportSendReliableOrderedBatchDeliversFramedPayloads(t *testing.T) {
	listener := NewListener(registry.NewRegistry(), Config{Transport: TransportWebTransport})

	onConnectErr := make(chan error, 1)
	listener.OnConnect(func(sess *Session) {
		onConnectErr <- listener.SendReliableOrderedBatch(sess.ID, [][]byte{
			[]byte("frame-one"),
			[]byte("frame-two"),
			[]byte("frame-three"),
		})
	})

	transportURL := startTestWebTransportListener(t, listener)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	_, wtSession, err := dialer.Dial(ctx, transportURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer wtSession.CloseWithError(0, "")

	stream, err := wtSession.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	if _, err := stream.Write(nil); err != nil {
		t.Fatalf("prime reliable stream: %v", err)
	}

	rawDatagram, err := wtSession.ReceiveDatagram(ctx)
	if err != nil {
		t.Fatalf("ReceiveDatagram: %v", err)
	}
	packet, err := decodeDatagramPacket(rawDatagram)
	if err != nil {
		t.Fatalf("decodeDatagramPacket: %v", err)
	}
	if packet.Lane != datagramLaneReliableOrdered {
		t.Fatalf("packet lane = %d, want %d", packet.Lane, datagramLaneReliableOrdered)
	}
	frames := decodeReliableBatchPayload(t, packet.Payload)
	if got, want := len(frames), 3; got != want {
		t.Fatalf("frames len = %d, want %d", got, want)
	}
	for i, want := range [][]byte{
		[]byte("frame-one"),
		[]byte("frame-two"),
		[]byte("frame-three"),
	} {
		if !bytes.Equal(frames[i], want) {
			t.Fatalf("frame %d = %q, want %q", i, frames[i], want)
		}
	}

	select {
	case err := <-onConnectErr:
		if err != nil {
			t.Fatalf("OnConnect SendReliableOrderedBatch: %v", err)
		}
	default:
		t.Fatal("OnConnect was not called")
	}
}

func TestListenerWebTransportReliableDatagramCallbacksPreserveOrder(t *testing.T) {
	listener := NewListener(registry.NewRegistry(), Config{Transport: TransportWebTransport})

	connected := make(chan int64, 1)
	orderedSeen := make(chan []byte, 4)
	unorderedSeen := make(chan []byte, 4)
	listener.OnConnect(func(sess *Session) {
		connected <- sess.ID
	})
	listener.OnReliableOrdered(func(_ *Session, data []byte) {
		orderedSeen <- append([]byte(nil), data...)
	})
	listener.OnReliableUnordered(func(_ *Session, data []byte) {
		unorderedSeen <- append([]byte(nil), data...)
	})

	transportURL := startTestWebTransportListener(t, listener)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	_, wtSession, err := dialer.Dial(ctx, transportURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer wtSession.CloseWithError(0, "")

	stream, err := wtSession.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	if _, err := stream.Write(nil); err != nil {
		t.Fatalf("prime reliable stream: %v", err)
	}

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("session not connected")
	}

	unorderedPacket, err := encodeDatagramPacket(datagramPacket{
		Sequence:  1,
		Lane:      datagramLaneReliableUnordered,
		MessageID: 1,
		Payload:   []byte("u1"),
		ACK:       datagramACK{Sequence: 0, Mask: ackMask128{}},
	})
	if err != nil {
		t.Fatalf("encodeDatagramPacket unordered: %v", err)
	}
	orderedSecond, err := encodeDatagramPacket(datagramPacket{
		Sequence:        2,
		Lane:            datagramLaneReliableOrdered,
		MessageID:       3,
		OrderedSequence: 1,
		Payload:         []byte("o2"),
		ACK:             datagramACK{Sequence: 0, Mask: ackMask128{}},
	})
	if err != nil {
		t.Fatalf("encodeDatagramPacket ordered second: %v", err)
	}
	orderedFirst, err := encodeDatagramPacket(datagramPacket{
		Sequence:        3,
		Lane:            datagramLaneReliableOrdered,
		MessageID:       2,
		OrderedSequence: 0,
		Payload:         []byte("o1"),
		ACK:             datagramACK{Sequence: 0, Mask: ackMask128{}},
	})
	if err != nil {
		t.Fatalf("encodeDatagramPacket ordered first: %v", err)
	}

	if err := wtSession.SendDatagram(unorderedPacket); err != nil {
		t.Fatalf("SendDatagram unordered: %v", err)
	}
	if err := wtSession.SendDatagram(orderedSecond); err != nil {
		t.Fatalf("SendDatagram ordered second: %v", err)
	}
	if err := wtSession.SendDatagram(orderedFirst); err != nil {
		t.Fatalf("SendDatagram ordered first: %v", err)
	}

	select {
	case got := <-unorderedSeen:
		if !bytes.Equal(got, []byte("u1")) {
			t.Fatalf("unordered callback = %q, want %q", got, []byte("u1"))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for unordered callback")
	}

	for i, want := range [][]byte{[]byte("o1"), []byte("o2")} {
		select {
		case got := <-orderedSeen:
			if !bytes.Equal(got, want) {
				t.Fatalf("ordered callback %d = %q, want %q", i, got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for ordered callback %d", i)
		}
	}
}

func TestListenerWebTransportExpandedAckWindowStopsDeepOrderedResends(t *testing.T) {
	listener := NewListener(registry.NewRegistry(), Config{Transport: TransportWebTransport})

	onConnectErr := make(chan error, 1)
	connected := make(chan *Session, 1)
	listener.OnConnect(func(sess *Session) {
		connected <- sess
		for i := 0; i < 64; i++ {
			if err := listener.SendReliableOrdered(sess.ID, []byte{byte(i)}); err != nil {
				onConnectErr <- err
				return
			}
		}
		onConnectErr <- nil
	})

	transportURL := startTestWebTransportListener(t, listener)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	_, wtSession, err := dialer.Dial(ctx, transportURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer wtSession.CloseWithError(0, "")

	stream, err := wtSession.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	if _, err := stream.Write(nil); err != nil {
		t.Fatalf("prime reliable stream: %v", err)
	}

	var sess *Session
	select {
	case sess = <-connected:
	case <-ctx.Done():
		t.Fatal("session not connected")
	}
	var receipts sequenceWindow
	var messages [64]bool
	unique := 0
	receive := func(raw []byte) datagramPacket {
		t.Helper()
		packet, err := decodeDatagramPacket(raw)
		if err != nil {
			t.Fatalf("decodeDatagramPacket: %v", err)
		}
		receipts.Accept(packet.Sequence)
		if packet.Flags&datagramFlagAckOnly != 0 {
			return packet
		}
		if packet.Lane != datagramLaneReliableOrdered || packet.OrderedSequence >= uint16(len(messages)) || packet.MessageID != packet.OrderedSequence || len(packet.Payload) != 1 || packet.Payload[0] != byte(packet.OrderedSequence) {
			t.Fatalf("unexpected ordered message: %+v", packet)
		}
		if !messages[packet.OrderedSequence] {
			messages[packet.OrderedSequence] = true
			unique++
		}
		return packet
	}
	// Hold the first ACK until it covers packets beyond the legacy window.
	// QUIC can pack many small datagrams into one packet. Waiting for all 64
	// before acknowledging any can overflow the HTTP/3 receive queue on
	// every retry, since the sender repeats the entire unacknowledged burst.
	for {
		rawDatagram, err := wtSession.ReceiveDatagram(ctx)
		if err != nil {
			t.Fatalf("waiting for an expanded ACK after %d unique messages: %v", unique, err)
		}
		receive(rawDatagram)
		mask := receipts.Snapshot().Mask
		if mask[1]|mask[2]|mask[3] != 0 {
			break
		}
	}

	select {
	case err := <-onConnectErr:
		if err != nil {
			t.Fatalf("OnConnect SendReliableOrdered: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("OnConnect did not finish")
	}

	var ackSequence uint16
	acknowledge := func() {
		t.Helper()
		ackSequence++
		ackPacket, err := encodeDatagramPacket(datagramPacket{
			Sequence: ackSequence,
			Flags:    datagramFlagAckOnly,
			ACK:      receipts.Snapshot(),
		})
		if err != nil {
			t.Fatalf("encodeDatagramPacket ack: %v", err)
		}
		if err := wtSession.SendDatagram(ackPacket); err != nil {
			t.Fatalf("SendDatagram ack: %v", err)
		}
	}
	acknowledge()

	// Acknowledge the rest of the burst and any retries until the sender
	// has processed the ACKs and its queue is empty.
	var settledNextSequence uint16
	for {
		sess.protocolMu.Lock()
		pending := len(sess.protocol.pendingOrdered)
		settledNextSequence = sess.protocol.nextPacketSeq
		sess.protocolMu.Unlock()
		if pending == 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			t.Fatalf("ACKs did not settle %d pending messages: %v", pending, err)
		}
		pollCtx, pollCancel := context.WithTimeout(ctx, 10*time.Millisecond)
		rawDatagram, err := wtSession.ReceiveDatagram(pollCtx)
		pollCancel()
		if err == nil {
			receive(rawDatagram)
		} else if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ReceiveDatagram while settling ACKs: %v", err)
		}
		acknowledge()
	}
	if unique != len(messages) {
		t.Fatalf("sender settled after %d unique messages, want %d", unique, len(messages))
	}
	// A datagram already selected before settlement can arrive afterward. The
	// protocol sequence counter distinguishes it from a newly scheduled retry.
	dctx, dcancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer dcancel()
	for {
		rawDatagram, err := wtSession.ReceiveDatagram(dctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				break
			}
			t.Fatalf("ReceiveDatagram after ack: %v", err)
		}
		packet := receive(rawDatagram)
		if packet.Sequence == settledNextSequence || seqGreater(packet.Sequence, settledNextSequence) {
			t.Fatalf("new datagram scheduled after ACK settlement: lane=%d packetSeq=%d firstUnscheduled=%d", packet.Lane, packet.Sequence, settledNextSequence)
		}
	}
	sess.protocolMu.Lock()
	remaining, nextSequence := len(sess.protocol.pendingOrdered), sess.protocol.nextPacketSeq
	sess.protocolMu.Unlock()
	if remaining != 0 || nextSequence != settledNextSequence || sess.IsClosing() {
		t.Fatalf("sender changed after ACK settlement: pending=%d nextPacket=%d want=%d closing=%t", remaining, nextSequence, settledNextSequence, sess.IsClosing())
	}
}

func TestListenerWebTransportKeepsQuietSessionAlive(t *testing.T) {
	listener := NewListener(registry.NewRegistry(), Config{Transport: TransportWebTransport})
	connected := make(chan struct{}, 1)
	messages := make(chan []byte, 1)
	listener.OnConnect(func(*Session) { connected <- struct{}{} })
	listener.OnMessage(func(_ *Session, payload []byte) { messages <- append([]byte(nil), payload...) })
	transportURL := startTestWebTransportListener(t, listener)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		QUICConfig:      &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true, MaxIdleTimeout: 5 * time.Second},
	}
	_, session, err := dialer.Dial(ctx, transportURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.CloseWithError(0, "")
	stream, err := session.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stream.Write(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("server did not admit stream")
	}
	// No application frames, datagrams or client keepalives are sent during
	// more than two negotiated idle periods. QUIC advertises at least five
	// seconds of idle timeout, and clamps the server's default keepalive period
	// to the peer's shorter idle timeout.
	select {
	case <-session.Context().Done():
		t.Fatalf("quiet session expired: %v", context.Cause(session.Context()))
	case <-time.After(11 * time.Second):
	}
	if err = stream.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err = writeReliableFrame(stream, []byte("after idle")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-messages:
		if string(got) != "after idle" {
			t.Fatalf("message=%q", got)
		}
	case <-ctx.Done():
		t.Fatal("quiet session did not deliver subsequent application traffic")
	}
}
