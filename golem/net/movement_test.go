package net

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

func TestMovementSlabMixedSessions(t *testing.T) {
	for _, size := range []int{32, 1166} {
		rec := bytes.Repeat([]byte{7}, size-4)
		slab := AppendMovementFrame(nil, rec, 4)
		prev := bytes.Clone(slab)
		frames := []SlabFrame{{Len: uint32(size)}}
		for _, timed := range []bool{false, true, false} {
			rel, dg := &captureReliableChannel{}, &captureDatagramChannel{}
			s := newSession(1, rel, dg, rel.Close)
			s.movement = timed
			var w StreamWakes
			owner := &countingReleaser{}
			if err := w.SendMovementSlabPrevalidated(s, 99, slab, frames, owner, time.Now(), 1<<32+7); err != nil {
				t.Fatal(err)
			}
			w.Flush()
			if err := s.drainOutbound(context.Background()); err != nil {
				t.Fatal(err)
			}
			p, err := decodeDatagramPacket(dg.writes[0])
			if err != nil || p.StateToken != 99 || owner.releases.Load() != 1 || !bytes.Equal(slab, prev) {
				t.Fatalf("bad submission: %v", err)
			}
			if !timed {
				if !bytes.Equal(p.Payload, AppendCompactStateDatagramFrame(nil, rec)) {
					t.Fatal("legacy framing")
				}
				continue
			}
			if len(dg.writes[0]) != size+34 {
				t.Fatal(len(dg.writes[0]))
			}
			b, low, ok := netwire.SplitMovementBatch(p.Payload)
			frame, rest, age, valid := netwire.NextMovementRecord(b, true)
			if !ok || !valid || low != 7 || age != 4 || len(rest) != 0 || !bytes.Equal(frame, rec) {
				t.Fatal(low, age, valid)
			}
		}
	}
}

func TestMovementPackedBoundary(t *testing.T) {
	a, b := bytes.Repeat([]byte{7}, 579), bytes.Repeat([]byte{8}, 579)
	slab := AppendMovementFrame(nil, a, 2)
	slab = AppendMovementFrame(slab, b, 1)
	if len(slab) != MovementPayloadBudget(true) {
		t.Fatal(len(slab))
	}
	for _, timed := range []bool{true, false} {
		rel, dg := &captureReliableChannel{}, &captureDatagramChannel{}
		s := newSession(1, rel, dg, rel.Close)
		s.movement = timed
		var wakes StreamWakes
		if err := wakes.SendMovementSlabPrevalidated(s, 99, slab, []SlabFrame{{Len: 583}, {Off: 583, Len: 583}}, nil, time.Now(), 6); err != nil {
			t.Fatal(err)
		}
		wakes.Flush()
		if err := s.drainOutbound(context.Background()); err != nil {
			t.Fatal(err)
		}
		p, err := decodeDatagramPacket(dg.writes[0])
		if err != nil {
			t.Fatal(err)
		}
		if !timed {
			if !bytes.Equal(p.Payload, AppendCompactStateDatagramFrame(AppendCompactStateDatagramFrame(nil, a), b)) {
				t.Fatal("legacy projection")
			}
		} else {
			frames, tick, ok := netwire.SplitMovementBatch(p.Payload)
			f, rest, age, first := netwire.NextMovementRecord(frames, true)
			g, rest, age2, second := netwire.NextMovementRecord(rest, false)
			if !ok || !first || !second || tick != 6 || len(rest) != 0 || age != 2 || age2 != 1 || !bytes.Equal(f, a) || !bytes.Equal(g, b) {
				t.Fatal("timed projection")
			}
		}
	}
}
