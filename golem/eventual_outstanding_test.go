package golem

import (
	"bytes"
	"math"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/interest"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/internal/netwire"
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

func TestOutstandingMasksArenaPrefix(t *testing.T) {
	for _, tc := range []struct {
		name    string
		packets int
	}{{"fits", 1}, {"split", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			s, peer, stream, sid := replicationTestPeer(t, 8)
			var entities [4]*parityDirect
			for i := range entities {
				e := &parityDirect{parityEntity: &parityEntity{}}
				e.id, e.revision = int64(i+1), 1
				if err := s.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
				entities[i] = e
			}
			s.AssignFOI(sid, 1, 10, 1)
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			// Fix the order so a quiet slot separates the prepared prefix from
			// the overlapping change. The final change needs public redaction.
			span := interest.SessionDiffSpan{SessionID: sid}
			for _, e := range entities {
				mustReadReliableFrame(t, stream)
				slot, ok := s.interest.LookupSlot(e.id)
				if !ok {
					t.Fatal(e.id)
				}
				span.StayedDirect = append(span.StayedDirect, slot)
			}
			s.diffArena.Sessions = append(s.diffArena.Sessions, span)
			tracker := s.eventualTracker(sid)
			tracker.markSent(s.nextEventualStateToken(), []eventualStateChange{{id: 3, mask: 2}})
			if tc.packets == 2 {
				// Two one-field records fit exactly until the repeated bit adds a byte.
				entities[0].padding = golemnet.EventualStateDatagramPayloadBudget() - 16
			}
			entities[0].change(1)
			entities[2].change(1)
			entities[3].change(5)
			if err := s.deliverInterestDatagramArenaTick(nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if stats := s.ReplicationStats(); stats.DatagramBatchedFrames != 3 || stats.DatagramWirePayloads != tc.packets {
				t.Fatal(stats)
			}
			wireMasks := map[int64]uint64{1: 1, 3: 3, 4: 1}
			for range tc.packets {
				p, err := netwire.DecodePacket(receiveReplicationDatagram(t, peer))
				if err != nil {
					t.Fatal(err)
				}
				changes, ok := tracker.inFlightChangesForToken(p.StateToken)
				if !ok {
					t.Fatal("missing packet tracking")
				}
				var want []byte
				for _, ch := range changes {
					mask, ok := wireMasks[ch.id]
					if !ok || ch.mask != 1 {
						t.Fatalf("unexpected tracked change %+v", ch)
					}
					delete(wireMasks, ch.id)
					want = golemnet.AppendCompactStateDatagramFrame(want, entities[ch.id-1].compactRecord(nil, mask))
				}
				if !bytes.Equal(p.Payload, want) {
					t.Fatalf("packet bytes disagree with the tracked records %+v", changes)
				}
			}
			if len(wireMasks) != 0 {
				t.Fatalf("missing records %v", wireMasks)
			}
		})
	}
}

func TestOutstandingMasksQuietTicks(t *testing.T) {
	s, peer, stream, sid := replicationTestPeerWith(t, ServerConfig{CellSize: 8, StateUpdateLane: StateUpdateLaneDatagram})
	anchor := &parityDirect{parityEntity: &parityEntity{}}
	other := &parityDirect{parityEntity: &parityEntity{}}
	anchor.id, other.id, other.x = 1, 2, 1000
	for _, e := range []*parityDirect{anchor, other} {
		if err := s.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
	}
	step := func() {
		t.Helper()
		if err := s.runInterestTick(); err != nil {
			t.Fatal(err)
		}
	}
	s.AssignFOI(sid, anchor.id, 10, 1)
	step()
	mustReadReliableFrame(t, stream)
	anchor.change(2)
	step()
	receiveReplicationDatagram(t, peer)
	tracker := s.eventualTracker(sid)
	index := s.outstandingMasks(tracker)
	if index.mask(anchor.id) != 2 {
		t.Fatal("expected an unacknowledged field")
	}
	before := index.generation
	step()
	if index.generation != before {
		t.Fatal("rebuilt outstanding masks on a quiet tick")
	}
	other.change(1)
	step()
	if index.generation != before {
		t.Fatal("rebuilt outstanding masks for an out-of-view change")
	}
	anchor.change(1)
	step()
	p, err := netwire.DecodePacket(receiveReplicationDatagram(t, peer))
	if err != nil || index.generation != before+1 || !bytes.Equal(p.Payload, golemnet.AppendCompactStateDatagramFrame(nil, anchor.compactRecord(nil, 3))) {
		t.Fatalf("expected one rebuild and both fields after quiet ticks, got %x (%v)", p.Payload, err)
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
