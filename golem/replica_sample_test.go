package golem

import (
	"bytes"
	"testing"
)

const (
	visibleField uint64 = 1 << 8
	hiddenField  uint64 = 1 << 53
)

func sampledActor() *ownerScopedTickEntity {
	return &ownerScopedTickEntity{
		interestTickEntity: interestTickEntity{
			id: 7, x: -51, revision: 1, full: []byte("owner state"), flush: []byte("owner delta"),
			compact: []byte("owner record"),
		},
		publicFull: []byte("visible state"), publicFlush: []byte("visible delta"),
		publicCompact: []byte("visible record"), ownerMask: hiddenField,
	}
}

func TestReplicaSampleProjections(t *testing.T) {
	for _, lane := range []StateUpdateLane{StateUpdateLaneStream, StateUpdateLaneDatagram} {
		t.Run(string(lane), func(t *testing.T) {
			workers := testWorkers(t)
			a, b := workers[0], workers[1]
			a.config.StateUpdateLane, b.config.StateUpdateLane = lane, lane
			e := sampledActor()
			if err := a.CreateEntity(e, 51); err != nil {
				t.Fatal(err)
			}
			driveWorker(t, a)
			driveWorker(t, b)
			initial := b.replicas[e.id].sample
			driveWorker(t, a) // a quiet tick is not a missed sample
			e.revision++
			e.flushMask = visibleField | hiddenField
			wantCompact, _ := e.MarshalCompactDeltaMask(e.flushMask)
			wantPublic, _ := e.MarshalCompactDeltaMask(visibleField)
			driveWorker(t, a)
			e.full[0], e.publicFull[0], e.flush[0], e.publicFlush[0], e.compact[0], e.publicCompact[0] = 'x', 'x', 'x', 'x', 'x', 'x'
			driveWorker(t, b)
			r := b.replicas[e.id]
			s := r.sample
			if !r.incremental || s.mask != e.flushMask || s.publicMask != visibleField || s.base != 1 || s.publicBase != 1 || s.baseSequence != initial.Sequence || s.Sequence != initial.Sequence+2 {
				t.Fatalf("incorrect published baselines: %+v", s)
			}
			if string(s.full) != "owner state" || string(s.State) != "visible state" || string(s.delta) != "owner delta" || string(s.publicDelta) != "visible delta" {
				t.Fatalf("published bytes changed: %+v", s)
			}
			if lane == StateUpdateLaneStream {
				if s.compact != nil || s.publicCompact != nil {
					t.Fatal("stream publication encoded compact records")
				}
			} else if !bytes.Equal(s.compact, wantCompact) || !bytes.Equal(s.publicCompact, wantPublic) {
				t.Fatalf("compact projections %q and %q", s.compact, s.publicCompact)
			}

			e.flushMask = hiddenField
			for range 2 {
				e.revision++
				driveWorker(t, a)
			}
			driveWorker(t, b)
			if r.incremental || r.reason != replicaCoalesced || !r.suppressPublic || r.sample.publicDelta != nil || r.sample.publicCompact != nil || r.sample.publicRevision != s.Revision {
				t.Fatalf("coalesced private changes escaped: %+v", r)
			}
			if _, send, err := b.streamDeltaForSession(23, e.id, r.sample.full, map[int64][]byte{}, map[int64][]byte{}); err != nil || send {
				t.Fatal("public stream leaked private activity", err)
			}
			if _, send := b.eventualChangeForSession(23, b.eventualChangeForDelta(e.id)); send {
				t.Fatal("private change queued for public recipient")
			}
			e.flushMask = visibleField
			e.revision++
			driveWorker(t, a)
			e.flushMask = hiddenField
			e.revision++
			driveWorker(t, a)
			driveWorker(t, b)
			if r.incremental || r.suppressPublic || r.reason != replicaCoalesced {
				t.Fatal("coalesced public change did not force public baseline")
			}
			e.revision++
			e.flushMask = visibleField
			driveWorker(t, a)
			driveWorker(t, b)
			if !r.incremental || r.sample.base != 6 || r.sample.publicBase != 5 {
				t.Fatalf("bad recovery baselines: %+v", r.sample)
			}
		})
	}
}

func TestReplicaSampleFences(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	e := sampledActor()
	if err := a.CreateEntity(e, 51); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	driveWorker(t, b)
	r := b.replicas[e.id]
	prev := r.sample
	e.revision++
	e.flushMask = visibleField
	driveWorker(t, a)
	batch := b.inbox.drain()
	defer b.inbox.recycle(batch)
	if len(batch) != 1 {
		t.Fatal("missing publication")
	}
	u := batch[0]
	for _, alter := range []func(*sample){
		func(s *sample) { s.Generation++ }, func(s *sample) { s.Sequence++ },
		func(s *sample) { s.Authority++ }, func(s *sample) { s.ID++ },
	} {
		bad := *u.value
		alter(&bad)
		copy := u
		copy.value = &bad
		b.inbox.offerBatch([]update{copy})
		if err := b.receiveReplicas(); err != nil || r.sample != prev {
			t.Fatal("accepted inconsistent publication", err)
		}
	}
	for _, alter := range []func(*sample){
		func(s *sample) { s.base++ }, func(s *sample) { s.publicBase++ }, func(s *sample) { s.baseSequence++ },
		func(s *sample) { s.Generation++ }, func(s *sample) { s.owner++ },
	} {
		bad := *u.value
		alter(&bad)
		if r.classify(&bad) == replicaDelta {
			t.Fatal("accepted incompatible baseline")
		}
	}
	b.inbox.offerBatch(batch)
	driveWorker(t, b)
	if !r.incremental {
		t.Fatal("valid incremental rejected")
	}
	if err := b.acceptSample(prev, r.revoked); err != nil || r.sample != u.value {
		t.Fatal("stale sequence replayed", err)
	}
}
