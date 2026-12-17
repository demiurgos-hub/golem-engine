package net

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type countingReleaser struct {
	releases atomic.Int32
}

func (r *countingReleaser) Release() { r.releases.Add(1) }

type releaseCallback func()

func (fn releaseCallback) Release() { fn() }

func TestListenerSlabReleaseReentersShutdown(t *testing.T) {
	for _, mode := range []string{"empty", "closing", "overflow", "queued"} {
		t.Run(mode, func(t *testing.T) {
			l := NewListener(nil, Config{Transport: TransportWebTransport})
			s := newSession(1, &captureReliableChannel{}, &captureDatagramChannel{}, nil)
			l.addSession(s)
			frames := []SlabFrame{{Len: 1}}
			switch mode {
			case "empty":
				frames = nil
			case "closing":
				s.beginClose("")
			case "overflow":
				for i := range sendBufSize {
					if err := s.SendEventualState(uint64(i+1), []byte("x")); err != nil {
						t.Fatal(err)
					}
				}
			}
			var calls atomic.Int32
			owner := releaseCallback(func() {
				calls.Add(1)
				l.CloseSessions()
			})
			done := make(chan error, 1)
			go func() {
				err := l.SendEventualSlabOwned(s.ID, 999, []byte("x"), frames, owner)
				if mode == "queued" {
					s.Close()
				}
				done <- err
			}()
			select {
			case err := <-done:
				rejected := mode == "closing" || mode == "overflow"
				if !rejected && err != nil || rejected && !errors.Is(err, ErrSessionNotFound) {
					t.Fatalf("unexpected submission result: %v", err)
				}
				if calls.Load() != 1 || !s.IsClosing() {
					t.Fatalf("releases=%d closing=%t", calls.Load(), s.IsClosing())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("owner could not re-enter listener shutdown")
			}
		})
	}
}

func TestConcurrentSlabRejection(t *testing.T) {
	l := NewListener(nil, Config{Transport: TransportWebTransport})
	s := newSession(1, &captureReliableChannel{}, &captureDatagramChannel{}, nil)
	l.addSession(s)
	const extra = 16
	var owners [sendBufSize + extra]countingReleaser
	payload := []byte{1}
	frames := []SlabFrame{{Len: 1}}
	send := func(i int) error {
		if i%2 == 0 {
			return l.SendEventualSlabOwned(s.ID, uint64(i+1), payload, frames, &owners[i])
		}
		var wakes StreamWakes
		defer wakes.Flush()
		return wakes.SendEventualSlabPrevalidated(s, uint64(i+1), payload, frames, &owners[i], time.Now())
	}
	for i := range sendBufSize {
		if err := send(i); err != nil {
			t.Fatal(err)
		}
	}
	results := make(chan error, extra)
	for i := range extra {
		go func() { results <- send(sendBufSize + i) }()
	}
	timeout := time.After(3 * time.Second)
	for range extra {
		select {
		case err := <-results:
			if !errors.Is(err, ErrSessionNotFound) {
				t.Fatalf("rejected send returned %v", err)
			}
		case <-timeout:
			t.Fatal("blocked on concurrent rejection")
		}
	}
	select {
	case <-s.closeDone:
	case <-timeout:
		t.Fatal("session did not close")
	}
	for i := range owners {
		if n := owners[i].releases.Load(); n != 1 {
			t.Fatalf("owner %d released %d times", i, n)
		}
	}
	if err := l.SendEventualStateOwned(s.ID, 999, payload); err != nil {
		t.Fatalf("legacy owned send: %v", err)
	}
	if err := l.SendEventualState(s.ID, 999, payload); err != nil {
		t.Fatalf("legacy copied send: %v", err)
	}
}

func TestEventualSlabEncodesAndReleasesExactlyOnce(t *testing.T) {
	reliable := &captureReliableChannel{}
	datagrams := &captureDatagramChannel{}
	sess := newSession(1, reliable, datagrams, reliable.Close)

	slab := []byte("XXXXfirst-frameYYYYsecond-frameZZZZ")
	frames := []SlabFrame{
		{Off: 4, Len: 11},  // "first-frame"
		{Off: 19, Len: 12}, // "second-frame"
	}
	owner := &countingReleaser{}
	var wakes StreamWakes
	now := time.Now()
	if err := wakes.SendEventualSlabPrevalidated(sess, 77, slab, frames, owner, now); err != nil {
		t.Fatalf("SendEventualSlabPrevalidated: %v", err)
	}
	wakes.Flush()
	if sess.eventualQ.len() != 1 {
		t.Fatalf("eventualQ.len() = %d, want 1", sess.eventualQ.len())
	}

	if err := sess.drainOutbound(context.Background()); err != nil {
		t.Fatalf("drainOutbound: %v", err)
	}
	if got := owner.releases.Load(); got != 1 {
		t.Fatalf("owner releases = %d, want 1", got)
	}
	if len(datagrams.writes) != 1 {
		t.Fatalf("datagram writes = %d, want 1", len(datagrams.writes))
	}
	pkt, err := decodeDatagramPacket(datagrams.writes[0])
	if err != nil {
		t.Fatalf("decodeDatagramPacket: %v", err)
	}
	if pkt.Lane != datagramLaneEventualState || pkt.StateToken != 77 {
		t.Fatalf("packet header = %+v", pkt)
	}
	if want := []byte("first-framesecond-frame"); !bytes.Equal(pkt.Payload, want) {
		t.Fatalf("payload = %q, want %q", pkt.Payload, want)
	}
}

func TestEventualSlabReleaseOnCloseOverflowAndReject(t *testing.T) {
	// Unsupported session (WebSocket) releases owner immediately.
	ws := newSession(2, &captureReliableChannel{}, nil, nil)
	wsOwner := &countingReleaser{}
	var wakes StreamWakes
	if err := wakes.SendEventualSlabPrevalidated(ws, 1, []byte("a"), []SlabFrame{{Off: 0, Len: 1}}, wsOwner, time.Now()); !errors.Is(err, ErrReliableDatagramsNotSupported) {
		t.Fatalf("ws err = %v, want ErrReliableDatagramsNotSupported", err)
	}
	if wsOwner.releases.Load() != 1 {
		t.Fatalf("ws owner releases = %d, want 1", wsOwner.releases.Load())
	}

	// Empty frames releases owner immediately.
	sess := newSession(3, &captureReliableChannel{}, &captureDatagramChannel{}, nil)
	emptyOwner := &countingReleaser{}
	if err := wakes.SendEventualSlabPrevalidated(sess, 2, nil, nil, emptyOwner, time.Now()); err != nil {
		t.Fatalf("empty err = %v", err)
	}
	if emptyOwner.releases.Load() != 1 {
		t.Fatalf("empty owner releases = %d, want 1", emptyOwner.releases.Load())
	}

	// Fill queue to sendBufSize, then overflow: every owner must be released once.
	owners := make([]*countingReleaser, sendBufSize+1)
	slab := []byte("frame")
	frames := []SlabFrame{{Off: 0, Len: 5}}
	now := time.Now()
	for i := range owners {
		owners[i] = &countingReleaser{}
		err := wakes.SendEventualSlabPrevalidated(sess, uint64(i+1), slab, frames, owners[i], now)
		if i < sendBufSize && err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
		if i == sendBufSize && !errors.Is(err, ErrSessionNotFound) {
			t.Errorf("overflow returned %v, want ErrSessionNotFound", err)
		}
	}
	wakes.Flush()
	// Overflow triggers async closeNow(); wait for closeDone so closeAndDrain finishes.
	sess.waitClosed()
	for i, o := range owners {
		if got := o.releases.Load(); got != 1 {
			t.Fatalf("owner[%d] releases = %d, want 1", i, got)
		}
	}

	// Subsequent send on closed session releases owner and returns ErrSessionNotFound.
	lateOwner := &countingReleaser{}
	if err := wakes.SendEventualSlabPrevalidated(sess, 9999, slab, frames, lateOwner, now); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("closed err = %v, want ErrSessionNotFound", err)
	}
	if lateOwner.releases.Load() != 1 {
		t.Fatalf("late owner releases = %d, want 1", lateOwner.releases.Load())
	}
}

func TestEventualFeedbackOwnership(t *testing.T) {
	l := NewListener(nil, Config{Transport: TransportWebTransport})
	scratch := []EventualStateDelivery{{Token: 1}}
	var got []EventualStateDelivery
	hook := func(_ *Session, feedback []EventualStateDelivery) { got = feedback }
	l.OnEventualStateFeedback(hook)
	l.onEventualStateFeedback(nil, scratch)
	scratch[0].Token = 2
	if got[0].Token != 1 {
		t.Fatal("retained feedback overwritten by the next receive")
	}
	l.OnBorrowedEventualStateFeedback(func(_ *Session, feedback []EventualStateDelivery) {
		if &feedback[0] != &scratch[0] {
			t.Fatal("borrowed hook received a copy")
		}
	})
	l.onEventualStateFeedback(nil, scratch)
	l.OnEventualStateFeedback(nil)
	if l.onEventualStateFeedback != nil {
		t.Fatal("feedback hook was not cleared")
	}
}

func TestListenerSendEventualSlabOwnedReleasesOnErrors(t *testing.T) {
	l := NewListener(nil, Config{Transport: TransportWebTransport})
	for _, invalid := range []SlabFrame{{Off: 1, Len: 1}, {Off: ^uint32(0), Len: 2}} {
		release := &countingReleaser{}
		err := l.SendEventualSlabOwned(999, 1, []byte("x"), []SlabFrame{invalid}, release)
		if err == nil || errors.Is(err, ErrSessionNotFound) || release.releases.Load() != 1 {
			t.Fatalf("invalid frame %+v: %v, releases %d", invalid, err, release.releases.Load())
		}
	}
	owner := &countingReleaser{}
	if err := l.SendEventualSlabOwned(999, 1, []byte("x"), []SlabFrame{{Off: 0, Len: 1}}, owner); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("missing session err = %v, want ErrSessionNotFound", err)
	}
	if owner.releases.Load() != 1 {
		t.Fatalf("missing session releases = %d, want 1", owner.releases.Load())
	}

	oversizeOwner := &countingReleaser{}
	big := make([]byte, maxEventualStateDatagramPayloadBytes+1)
	if err := l.SendEventualSlabOwned(999, 1, big, []SlabFrame{{Off: 0, Len: uint32(len(big))}}, oversizeOwner); err == nil {
		t.Fatal("expected oversize error")
	}
	if oversizeOwner.releases.Load() != 1 {
		t.Fatalf("oversize releases = %d, want 1", oversizeOwner.releases.Load())
	}
}

func TestEventualAckDoesNotWakeWriter(t *testing.T) {
	state := newDatagramProtocolState()
	now := time.UnixMilli(1000)
	pkt, err := state.encodeEventualItemInto(eventualDatagramItem{token: 10, payload: []byte("state")}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	sent, err := decodeDatagramPacket(pkt)
	if err != nil {
		t.Fatal(err)
	}
	ack, err := encodeDatagramPacket(datagramPacket{
		Sequence: 1,
		Flags:    datagramFlagAckOnly,
		ACK:      datagramACK{Sequence: sent.Sequence},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, wake, err := state.handleIncoming(now.Add(time.Millisecond), ack)
	if err != nil {
		t.Fatal(err)
	}
	if wake {
		t.Fatal("eventual-only ACK should not wake outbound writer")
	}
	if len(state.inFlightEventual) != 0 {
		t.Fatalf("inFlightEventual len = %d, want 0", len(state.inFlightEventual))
	}
	fb := state.drainEventualFeedbackInto(nil)
	if len(fb) != 1 || fb[0].Token != 10 || !fb[0].Delivered {
		t.Fatalf("feedback = %+v, want delivered token 10", fb)
	}
}
