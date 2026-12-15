package net

import (
	"testing"
)

func TestStreamBatchLease(t *testing.T) {
	s := newSession(1, &captureReliableChannel{}, nil, nil)
	src := [][]byte{{1}, {2}}
	s.SendBatch(src)
	src[0] = []byte{42}
	s.SendBatch(src)
	a, b := <-s.streamSend, <-s.streamSend
	if a[0][0] != 1 || b[0][0] != 42 || &a[0] == &b[0] {
		t.Fatal("batch descriptors aliased")
	}
	s.releaseStream(b)
	if !s.streamCache.busy.Load() {
		t.Fatal("unrelated release")
	}
	s.releaseStream(a)
	s.SendBatch(src)
	c := <-s.streamSend
	if &c[0] != &a[0] || c[0][0] != 42 {
		t.Fatal("expected reusable storage")
	}
	s.releaseStream(c)
	var stamp listenerTickStamps
	stamp.Store(&tickStamp{frame: []byte{19}})
	s.tickStamps = &stamp
	s.SendBatch(src)
	stamped := <-s.streamSend
	if len(stamped) != 3 || stamped[0][0] != 19 || s.streamCache.busy.Load() {
		t.Fatal("stamping leaked lease")
	}
}

func TestStreamBatchCopyOwnsBytes(t *testing.T) {
	s := newSession(1, &captureReliableChannel{}, nil, nil)
	frames := [][]byte{{5}, {6}}
	s.SendBatchCopy(frames)
	frames[0][0] = 42
	s.SendBatchCopy(frames)
	frames[0][0] = 63
	a, b := <-s.streamSend, <-s.streamSend
	if a[0][0] != 5 || b[0][0] != 42 {
		t.Fatal("live payload aliased")
	}
	s.releaseStream(a)
	s.releaseStream(b)
	if n := testing.AllocsPerRun(100, func() {
		s.SendBatchCopy(frames)
		s.releaseStream(<-s.streamSend)
	}); n != 0 {
		t.Fatalf("warm batch allocated %v", n)
	}
}

func TestStreamLeaseLivesThroughFinalWrite(t *testing.T) {
	var lease, next StreamLease
	a := newSession(1, &captureReliableChannel{}, nil, nil)
	b := newSession(2, &captureReliableChannel{}, nil, nil)
	payload := []byte{43}
	frames := [][]byte{payload}
	a.SendSharedBatch(frames, &lease)
	b.SendSharedBatch(frames, &lease)
	b.SendSharedBatch(frames, &next)
	if !lease.Busy() || next.Busy() {
		t.Fatal("busy writer must copy")
	}
	first, second, copyBatch := <-a.streamSend, <-b.streamSend, <-b.streamSend
	if &first[0][0] != &payload[0] || &second[0][0] != &payload[0] {
		t.Fatal("lost shared bytes")
	}
	a.releaseStream(first)
	if !lease.Busy() {
		t.Fatal("released bytes before last write")
	}
	b.releaseStream(second)
	if lease.Busy() {
		t.Fatal("no writers remain")
	}
	payload[0] = 22
	if copyBatch[0][0] != 43 {
		t.Fatal("busy writer retained borrowed bytes")
	}
	var stamp listenerTickStamps
	stamp.Store(&tickStamp{frame: []byte{19}})
	a.tickStamps = &stamp
	a.SendSharedBatch(frames, &lease)
	if got := <-a.streamSend; lease.Busy() || len(got) != 2 || got[0][0] != 19 || got[1][0] != 22 {
		t.Fatal("stamp missing or retained lease")
	}
}
