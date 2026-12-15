package golem

import (
	"net/http/httptest"
	"slices"
	"testing"
)

type slotTickEntity struct {
	interestTickEntity
	handle *DirtyHandle
}

func (e *slotTickEntity) BindDirtyHandle(h *DirtyHandle) bool {
	e.handle = h
	return true
}

func TestDeliverySlotBounds(t *testing.T) {
	s := NewServer(ServerConfig{CellSize: 8, StateUpdateLane: StateUpdateLaneStream})
	// A custom wrapper delivers through metadata even for valid slots.
	s.listener.SetMessageWrapper(WrapEntityUpdate)
	e := &slotTickEntity{interestTickEntity: interestTickEntity{id: 1, full: []byte("spawn")}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	if err := s.runInterestTick(); err != nil {
		t.Fatal(err)
	}
	for _, slot := range []uint32{0, 1, 1 << 31, ^uint32(0)} {
		s.reg.SetInterestSlot(e.id, slot)
		e.flush = []byte("change")
		e.handle.Mark()
		if err := s.runInterestTick(); err != nil {
			t.Fatal(err)
		}
		if len(s.slotHot) != 1 || s.slotHot[0].AuthLenFlags == 0 || s.slotOwner[0].ID != e.id {
			t.Fatalf("slot %d did not resolve: %+v", slot, s.slotHot)
		}
	}
}

func TestBlindBroadcastIgnoresCallbackBatchEdits(t *testing.T) {
	for _, lane := range []StateUpdateLane{StateUpdateLaneStream, StateUpdateLaneDatagram} {
		t.Run(string(lane), func(t *testing.T) {
			// WebSocket clients also use the reliable fallback on the datagram lane.
			rig := newSpaceTestRigWith(t, false, 1, func(cfg *ServerConfig) {
				cfg.Transport, cfg.StateUpdateLane = TransportWebTransport, lane
			})
			a := &interestTickEntity{id: 1, full: []byte("first")}
			b := &interestTickEntity{id: 2, full: []byte("second")}
			for _, e := range []*interestTickEntity{a, b} {
				if err := rig.srv.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
			}
			rig.tick(t) // Reconcile the known set before testing blind delivery.
			readSpaceTokens(t, rig.conns[0])

			a.flush, b.flush = []byte("delta-a"), []byte("delta-b")
			called := false
			rig.srv.OnUpdates(func(batch [][]byte) {
				called = true
				if len(batch) != 2 {
					t.Fatalf("callback got %q", batch)
				}
				batch[0] = []byte("replacement")
				batch[1] = nil
			})
			rig.tick(t)
			got := readSpaceTokens(t, rig.conns[0])
			slices.Sort(got)
			if !called || !slices.Equal(got, []string{"delta-a", "delta-b"}) {
				t.Fatalf("callback called=%v, client received %q", called, got)
			}
		})
	}
}

func TestDeletionDuringUpdatesKeepsRemovalSnapshot(t *testing.T) {
	s := NewServer(ServerConfig{StateUpdateLane: StateUpdateLaneStream})
	var serialized, observed []RemovedEntity
	s.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) {
		serialized = append(serialized, RemovedEntity{ID: id, Revision: rev})
		return []byte("removed"), nil
	})
	s.ObserveReplication(func(f ReplicationFrame) { observed = append(observed, f.Removed...) })
	for _, id := range []int64{1, 2} {
		if err := s.CreateEntity(&interestTickEntity{id: id, revision: 10 * uint64(id), full: []byte("spawn")}); err != nil {
			t.Fatal(err)
		}
		s.SetEntityVisibilityGroup(id, "party")
	}
	if err := s.runBroadcastTick(); err != nil {
		t.Fatal(err)
	}
	s.DeleteEntity(1)
	s.OnUpdates(func([][]byte) { s.DeleteEntity(2) })
	if err := s.runBroadcastTick(); err != nil {
		t.Fatal(err)
	}
	s.OnUpdates(nil)
	if s.visibility.EntityGroup(1) != "" || s.visibility.EntityGroup(2) != "party" {
		t.Errorf("wrong visibility cleanup after first deletion")
	}
	if err := s.runBroadcastTick(); err != nil {
		t.Fatal(err)
	}
	want := []RemovedEntity{{ID: 1, Revision: 11}, {ID: 2, Revision: 21}}
	if !slices.Equal(observed, want) || !slices.Equal(serialized, want) || s.visibility.HasGroupedEntities() {
		t.Fatalf("removals observed %+v serialized %+v, want %+v", observed, serialized, want)
	}
}

func TestRetainUpdatesAcrossTicks(t *testing.T) {
	for _, mode := range []string{"interest", "spaced", "filtered", "blind"} {
		t.Run(mode, func(t *testing.T) {
			cfg := ServerConfig{StateUpdateLane: StateUpdateLaneStream}
			if mode == "interest" || mode == "spaced" {
				cfg.CellSize = 8
			}
			s := NewServer(cfg)
			run := s.runBroadcastTick
			if cfg.CellSize > 0 {
				run = s.runInterestTick
			}
			var batches [][][]byte
			s.OnUpdates(func(batch [][]byte) { batches = append(batches, batch) })
			payload := func(b byte) []byte { return append(make([]byte, 0, 8), b) }
			e := &interestTickEntity{id: 1, full: payload(1)}
			var space SpaceID
			if mode == "spaced" {
				space = 3
			}
			if err := s.CreateEntityIn(space, e); err != nil {
				t.Fatal(err)
			}
			if mode == "filtered" {
				s.SetEntityVisibilityGroup(1, "private")
			}
			for i := 1; i <= 3; i++ {
				if i > 1 {
					e.flush = payload(byte(i))
				}
				if err := run(); err != nil {
					t.Fatal(err)
				}
			}
			if len(batches) != 3 {
				t.Fatalf("got %d batches", len(batches))
			}
			for i, b := range batches {
				if len(b) != 1 || !slices.Equal(b[0], []byte{byte(i + 1)}) {
					t.Errorf("tick %d changed: %v", i+1, b)
				}
				if len(b) != cap(b) || len(b[0]) != cap(b[0]) {
					t.Errorf("tick %d retained spare capacity", i+1)
				}
			}
		})
	}
}

func TestArenaOrphanRemovalRevision(t *testing.T) {
	for _, lane := range []StateUpdateLane{StateUpdateLaneStream, StateUpdateLaneDatagram} {
		t.Run(string(lane), func(t *testing.T) {
			s := NewServer(ServerConfig{CellSize: 8, StateUpdateLane: lane})
			s.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
			e := &interestTickEntity{id: 1, full: []byte("spawn"), revision: 17}
			if err := s.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			s.AssignFOI(10, 1, 5, 1)
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			// Model the interval between computing the diff and flushing the registry.
			s.interest.UpdateGrid(s.reg)
			s.diffArena.NeedStayedIDs = s.usesDatagramStateUpdates()
			s.interest.ComputeDiffsInto(&s.diffArena, nil)
			s.RemoveFOI(10)
			s.DeleteEntity(1)
			if err := s.deliverInterestArenaTick(nil, nil); err != nil {
				t.Fatal(err)
			}
			if got := s.foiOrphanKnown[10][1]; got != 18 {
				t.Fatalf("recorded revision %d, want 18", got)
			}
		})
	}
}

func TestInterestScratchLifetime(t *testing.T) {
	for _, lane := range []StateUpdateLane{StateUpdateLaneStream, StateUpdateLaneDatagram} {
		t.Run(string(lane), func(t *testing.T) {
			s := NewServer(ServerConfig{CellSize: 8, StateUpdateLane: lane})
			httpSrv := httptest.NewServer(s.WebSocketHandler())
			defer httpSrv.Close()
			a := mustDialGameClient(t, "ws"+httpSrv.URL[4:])
			defer a.CloseNow()
			id := waitForSessionIDs(t, s, 1)[0]
			b := mustDialGameClient(t, "ws"+httpSrv.URL[4:])
			defer b.CloseNow()
			ids := waitForSessionIDs(t, s, 2)
			s.AssignFOI(id, 1, 20, 1)
			s.AssignFOI(ids[1], 1, 2, 1)
			e := &interestTickEntity{id: 1, full: []byte("anchor")}
			for _, entity := range []*interestTickEntity{e, {id: 2, x: 10, full: []byte("other")}} {
				if err := s.CreateEntity(entity); err != nil {
					t.Fatal(err)
				}
			}
			check := func() {
				t.Helper()
				for _, entry := range s.sessionEntries[:cap(s.sessionEntries)] {
					if entry.Session != nil {
						t.Error("session reference retained")
						break
					}
				}
				for _, span := range s.diffArena.Sessions[:cap(s.diffArena.Sessions)] {
					if span.StayedDirect != nil {
						t.Error("borrowed slots retained")
						break
					}
				}
				scratch := &s.replicationScratch
				for _, f := range scratch.streamFrames[:cap(scratch.streamFrames)] {
					if f != nil {
						t.Error("stream frame retained")
						break
					}
				}
				if len(scratch.wrappedFull)+len(scratch.wrappedDeltas)+len(scratch.deltaData) != 0 {
					t.Error("cached frames retained")
				}
			}
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			check()
			b.CloseNow()
			waitForSessionIDs(t, s, 1)
			e.flush = []byte("change")
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			check()
			// Oversized deltas fail during delivery, after session snapshots are borrowed.
			e.flush = make([]byte, 256*1024+1)
			if err := s.runInterestTick(); err == nil {
				t.Fatal("oversized update was accepted")
			}
			check()
			if cap(s.sessionEntries) < 2 || cap(s.replicationScratch.streamFrames) < 2 {
				t.Error("scratch storage was discarded")
			}
		})
	}
}
