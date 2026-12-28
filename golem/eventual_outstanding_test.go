package golem

import (
	"math"
	"testing"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

func TestOutstandingMasksCollisionsAndRetirement(t *testing.T) {
	var s Server
	a, b := s.eventualTracker(1), s.eventualTracker(2)
	if m := s.outstandingMasks(a); m != nil || m.mask(1) != 0 || s.eventualScratch.outstanding != nil {
		t.Fatal("empty tracker used scratch")
	}

	// All three share the low bits used for both masks and retirement tokens.
	const x, y, z int64 = 7, 7 + 1<<42, math.MinInt64 + 7
	const high = uint64(1) << 63
	check := func(tracker *eventualStateTracker, mx, my, mz uint64) {
		t.Helper()
		m := s.outstandingMasks(tracker)
		if m.mask(x) != mx || m.mask(y) != my || m.mask(z) != mz {
			t.Fatalf("masks = %x,%x,%x, want %x,%x,%x", m.mask(x), m.mask(y), m.mask(z), mx, my, mz)
		}
	}
	first := s.nextEventualStateToken()
	a.markSent(first, []eventualStateChange{{id: x, mask: 1}, {id: y, mask: 2}, {id: z, mask: 4}})
	s.clearEventualEntities([]int64{x}) // retirement predates the first index
	second := s.nextEventualStateToken()
	a.markSent(second, []eventualStateChange{{id: x, mask: high}, {id: y, mask: 8}, {id: z, mask: 16}})
	check(a, high, 10, 20)
	s.clearEventualEntities([]int64{y})
	third := s.nextEventualStateToken()
	a.markSent(third, []eventualStateChange{{id: x, mask: 32}, {id: y, mask: 64}})
	check(a, high|32, 64, 20)

	b.markSent(s.nextEventualStateToken(), []eventualStateChange{{id: z, mask: high}})
	check(b, 0, 0, high)
	check(a, high|32, 64, 20)
	a.applySingleFeedback(golemnet.EventualStateDelivery{Token: second, Delivered: true}, nil, nil, s.eventualRemoved)
	check(a, 32, 64, 4)
	a.applySingleFeedback(golemnet.EventualStateDelivery{Token: first}, nil, nil, s.eventualRemoved)
	if len(a.dirtySet) != 1 || a.dirtySet[z].mask != 4 {
		t.Fatalf("late loss requeued %+v", a.dirtySet)
	}
	s.pruneEventualRemoved()
	check(a, 32, 64, 0)
	a.refreshEntity(x)
	check(a, 0, 64, 0)
	a.clearEntity(y)
	if s.outstandingMasks(a) != nil {
		t.Fatal("empty tracker returned stale masks")
	}
}

func TestOutstandingMasksGenerationWrap(t *testing.T) {
	var s Server
	a, b := s.eventualTracker(1), s.eventualTracker(2)
	a.markSent(s.nextEventualStateToken(), []eventualStateChange{{id: 1, mask: 1}})
	m := s.outstandingMasks(a)
	b.markSent(s.nextEventualStateToken(), []eventualStateChange{{id: 2, mask: 2}, {id: 3, mask: 4}})
	s.clearEventualEntities([]int64{2})
	m.generation = math.MaxUint64
	m = s.outstandingMasks(b)
	if m.mask(1) != 0 || m.mask(2) != 0 || m.mask(3) != 4 {
		t.Fatal("generation wrap retained another session's mask or lost the retirement fence")
	}
}

func TestOutstandingMasksReuse(t *testing.T) {
	var s Server
	tracker := s.eventualTracker(1)
	changes := []eventualStateChange{{id: 1, mask: 1}, {id: 1 + 1<<40, mask: 2}}
	for range 8 {
		tracker.markSent(s.nextEventualStateToken(), changes)
	}
	if n := testing.AllocsPerRun(100, func() {
		m := s.outstandingMasks(tracker)
		if m.mask(1) != 1 || m.mask(1+1<<40) != 2 {
			t.Fatal("lost mask on reuse")
		}
	}); n != 0 {
		t.Fatalf("warmed mask scan allocated %v times", n)
	}
}
