package net

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

type testSlabLease int

func (l *testSlabLease) Release() { *l++ }

func TestReplicationBatchRefusal(t *testing.T) {
	for _, path := range []string{"general", "owned", "validated", "wakes", "slab"} {
		for _, stamp := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stamp=%t", path, stamp), func(t *testing.T) {
				s := newSession(1, nil, nil, nil)
				l := &Listener{sessions: map[int64]*Session{1: s}}
				if stamp {
					s.tickStamps = &l.tickStamp
					l.SetTickStamp(1, []byte{1})
				}
				var wakes StreamWakes
				var lease testSlabLease
				frames := [][]byte{{2}}
				enqueue := func() error {
					switch path {
					case "general":
						return l.SendReplicationBatch(s.ID, frames)
					case "owned":
						return s.SendBatchOwned(frames, &lease)
					case "validated":
						return s.SendBatchOwnedPrevalidated(frames, &lease)
					case "wakes":
						return wakes.SendBatchOwnedPrevalidated(s, frames, &lease)
					default:
						return wakes.SendSlabBatchPrevalidated(s, frames[0], []SlabFrame{{Len: 1}}, &lease, stamp)
					}
				}
				for range sendBufSize {
					s.Send(frames[0])
				}
				if stamp {
					l.SetTickStamp(2, []byte{3})
				}
				if err := enqueue(); !errors.Is(err, ErrSessionNotFound) || !s.IsClosing() {
					t.Fatalf("overflow returned %v, closing=%v", err, s.IsClosing())
				}
				s.waitClosed()
				if err := enqueue(); !errors.Is(err, ErrSessionNotFound) {
					t.Fatalf("closed session returned %v", err)
				}
				if path != "general" && lease != 2 {
					t.Fatalf("two rejected submissions released %d times", lease)
				}
			})
		}
	}
}

func TestSlabRingGrowthAndRelease(t *testing.T) {
	var q streamQueue
	var leases [sendBufSize]testSlabLease
	for i := range leases {
		data := []byte{byte(i), byte(i >> 8)}
		var stamp []byte
		if i%2 != 0 {
			stamp = []byte{17}
		}
		ok, closed, empty := q.pushSlab(data, []SlabFrame{{Len: 2}}, stamp, &leases[i])
		if !ok || closed || empty != (i == 0) {
			t.Fatalf("enqueue %d", i)
		}
	}
	if ok, closed, _ := q.pushCopy([]byte{22}, nil); ok || closed {
		t.Fatal("failed to enforce queue capacity")
	}
	var p streamPumpScratch
	for i := range len(leases) / 2 {
		frames, l, ok := q.popForPump(&p)
		if !ok || len(frames) != 1+i%2 || !slices.Equal(frames[len(frames)-1], []byte{byte(i), byte(i >> 8)}) {
			t.Fatalf("dequeue %d: %v", i, frames)
		}
		q.finishPump(&p, l)
	}
	q.closeAndDrain()
	q.closeAndDrain()
	for i, n := range leases {
		if n != 1 {
			t.Fatalf("item %d released %d times", i, n)
		}
	}
}

func TestIdleWriterWakeOnShutdown(t *testing.T) {
	for _, closeSession := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		s := newSession(12, &captureReliableChannel{}, nil, nil)
		done := make(chan struct{})
		go func() { defer close(done); s.writePump(ctx) }()
		if closeSession {
			s.CloseWithReason("test")
		}
		if !closeSession {
			cancel()
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("stalled write pump")
		}
		cancel()
	}
}

func TestSingleChunkFrameBudget(t *testing.T) {
	for _, n := range []int{1, 23, 1000, 6400, 6401} {
		size := SingleChunkFrameBudget(n)
		if size == 0 {
			if n <= 6400 {
				t.Fatalf("no frame budget for %v", n)
			}
			continue
		}
		f := make([]byte, size)
		batch := make([][]byte, n)
		for i := range batch {
			batch[i] = f
		}
		for _, kind := range []Transport{TransportWebTransport, TransportWebSocket} {
			if count, err := ValidateAndCountReliableStreamBatch(kind, batch); err != nil || count != 1 {
				t.Fatalf("frames %d transport %v count %v error %v", n, kind, count, err)
			}
		}
	}
}

func TestSlabRingWraparound(t *testing.T) {
	var q streamQueue
	var p streamPumpScratch
	var leases [3 * sendBufSize]testSlabLease
	// Hold one pending batch and reverse stamp parity after each full lap
	// so a reused ring entry must lose the previous batch's stamp.
	stamped := func(i int) bool { return (i+i/sendBufSize)%2 == 1 }
	pop := func(i int) {
		t.Helper()
		frames, l, ok := q.popForPump(&p)
		if !ok || l != &leases[i] || leases[i] != 0 {
			t.Fatalf("missing or misordered lease %d", i)
		}
		if stamped(i) {
			if len(frames) != 2 || !slices.Equal(frames[0], []byte{17, byte(i)}) {
				t.Fatalf("stamp %d: %v", i, frames)
			}
			frames = frames[1:]
		}
		if len(frames) != 1 || !slices.Equal(frames[0], []byte{byte(i), byte(i >> 8)}) {
			t.Fatalf("payload %d: %v", i, frames)
		}
		q.finishPump(&p, l)
	}
	for i := range leases {
		var stamp []byte
		if stamped(i) {
			stamp = []byte{17, byte(i)}
		}
		if ok, closed, _ := q.pushSlab([]byte{byte(i), byte(i >> 8)}, []SlabFrame{{Len: 2}}, stamp, &leases[i]); !ok || closed {
			t.Fatalf("enqueue %d", i)
		}
		if i > 0 {
			pop(i - 1)
		}
	}
	pop(len(leases) - 1)
	q.closeAndDrain()
	for i, n := range leases {
		if n != 1 {
			t.Fatalf("batch %d released %d times", i, n)
		}
	}
}
