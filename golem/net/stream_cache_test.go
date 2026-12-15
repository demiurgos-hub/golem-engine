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
