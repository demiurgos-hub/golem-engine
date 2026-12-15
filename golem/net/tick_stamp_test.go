package net

import (
	"bytes"
	"sync"
	"testing"
)

// TestTickStampLeadsTheFirstStreamMessageOfEachTick queues stream batches
// from several goroutines: the stamp of a tick is queued exactly once per
// session, before every batch queued after it was set, and StampSessions
// sends it alone only to a session that has not received it.
func TestTickStampLeadsTheFirstStreamMessageOfEachTick(t *testing.T) {
	var stamps listenerTickStamps
	s := newSession(1, nil, nil, nil)
	s.tickStamps = &stamps
	s.queueStream([][]byte{{9}})
	if got, ok := s.streamQ.popCopy(); !ok || len(got) != 1 || got[0][0] != 9 {
		t.Fatalf("unstamped batch = %v", got)
	}

	stamp := []byte("tick-1")
	stamps.Store(&tickStamp{tick: 1, frame: stamp})
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func() { defer wg.Done(); s.queueStream([][]byte{{byte(i)}}) }()
	}
	wg.Wait()
	stamped := 0
	for i := range 32 {
		batch, _ := s.streamQ.popCopy()
		if bytes.Equal(batch[0], stamp) {
			if i != 0 || len(batch) != 2 {
				t.Fatalf("stamp in batch %d: %q", i, batch)
			}
			stamped++
		}
	}
	if stamped != 1 {
		t.Fatalf("stamp queued %d times", stamped)
	}
	s.queueTickStamp()
	if s.streamQ.len() != 0 {
		t.Fatal("a stamped session got the stamp again")
	}

	next := []byte("tick-2")
	stamps.Store(&tickStamp{tick: 2, frame: next})
	s.queueTickStamp()
	if got, ok := s.streamQ.popCopy(); !ok || len(got) != 1 || !bytes.Equal(got[0], next) {
		t.Fatalf("heartbeat stamp = %q", got)
	}
	s.queueStream([][]byte{{7}})
	if got, ok := s.streamQ.popCopy(); !ok || len(got) != 1 || got[0][0] != 7 {
		t.Fatalf("batch after the heartbeat = %q", got)
	}
}
