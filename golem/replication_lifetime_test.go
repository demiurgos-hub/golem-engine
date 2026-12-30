package golem

import (
	"bytes"
	"cmp"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/internal/netwire"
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

func requireBlindBroadcast(t *testing.T, s *Server) {
	t.Helper()
	ids, live := s.listener.SessionIDs(), s.reg.All()
	s.interestMu.Lock()
	filtered := s.shouldFilterBroadcastLocked(ids, live, false)
	s.interestMu.Unlock()
	if filtered {
		t.Fatal("expected a blind broadcast after known-set reconciliation")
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
			rig.tickTokens(t, 0)

			a.flush, b.flush = []byte("delta-a"), []byte("delta-b")
			requireBlindBroadcast(t, rig.srv)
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
			got := rig.tickTokens(t, 0)
			slices.Sort(got)
			if !called || !slices.Equal(got, []string{"delta-a", "delta-b"}) {
				t.Fatalf("callback called=%v, client received %q", called, got)
			}
		})
	}
}

func TestWebTransportBlindBroadcastIgnoresCallbackBatchEdits(t *testing.T) {
	for _, lane := range []StateUpdateLane{StateUpdateLaneStream, StateUpdateLaneDatagram} {
		t.Run(string(lane), func(t *testing.T) {
			s, peer, stream, _ := replicationTestPeerWith(t, ServerConfig{StateUpdateLane: lane})
			e := &replicationContractEntity{interestTickEntity: interestTickEntity{id: 1, full: []byte("spawn"), revision: 1}}
			if err := s.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			if err := s.runBroadcastTick(); err != nil {
				t.Fatal(err)
			}
			if got := decodeServerTokens(t, mustReadReliableFrame(t, stream)); !slices.Equal(got, []string{"spawn"}) {
				t.Fatalf("initial spawn = %q", got)
			}
			requireBlindBroadcast(t, s)
			e.flush, e.revision = []byte("original-delta"), 2
			called := false
			s.OnUpdates(func(batch [][]byte) {
				if len(batch) != 1 || !bytes.Equal(batch[0], e.flush) {
					t.Fatalf("callback batch = %q", batch)
				}
				called = true
				batch[0] = []byte("replacement")
			})
			if err := s.runBroadcastTick(); err != nil {
				t.Fatal(err)
			}
			if !called {
				t.Fatal("missing callback")
			}
			if lane == StateUpdateLaneDatagram {
				if got := receiveReplicationDatagram(t, peer); !bytes.HasSuffix(got, e.flush) {
					t.Fatalf("datagram = %q", got)
				}
			} else if got := decodeServerTokens(t, mustReadReliableFrame(t, stream)); !slices.Equal(got, []string{string(e.flush)}) {
				t.Fatalf("reliable delta = %q", got)
			}
		})
	}
}

func revisionRemovalToken(id int64, rev uint64) ([]byte, error) {
	return fmt.Appendf(nil, "removed:%d@%d", id, rev), nil
}

// A marker queued after the tick bounds the reliable frames even when the
// client should receive nothing. A quiet timeout could miss a late duplicate.
func (r *spaceTestRig) tickTokens(t *testing.T, index int) []string {
	t.Helper()
	const end = "end-of-tick"
	if err := r.srv.listener.SendBatch(r.ids[index], [][]byte{WrapEntityUpdate([]byte(end))}); err != nil {
		t.Fatal(err)
	}
	var tokens []string
	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg, ok := <-r.conns[index].msgs:
			if !ok {
				t.Fatal("connection closed before tick marker")
			}
			tokens = append(tokens, decodeServerTokens(t, msg)...)
			if len(tokens) != 0 && tokens[len(tokens)-1] == end {
				return tokens[:len(tokens)-1]
			}
		case <-deadline:
			t.Fatalf("missing tick marker after %q", tokens)
		}
	}
}

func TestCallbackDeletionDuringFOIExit(t *testing.T) {
	for _, mode := range []string{"orphan-first", "orphan-last", "space-transition"} {
		t.Run(mode, func(t *testing.T) {
			clients, orphan := 2, 0
			if mode == "orphan-last" {
				orphan = 1
			} else if mode == "space-transition" {
				clients = 1
			}
			rig := newSpaceTestRig(t, true, clients)
			s := rig.srv
			s.SetRemovalSerializer(revisionRemovalToken)
			for _, e := range []*interestTickEntity{
				{id: 1, full: []byte("near")},
				{id: 2, full: []byte("target"), revision: 20},
				{id: 3, x: 50, full: []byte("far")},
			} {
				if err := s.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
			}
			for _, sid := range rig.ids {
				s.AssignFOI(sid, 1, 5, 1)
			}
			rig.tick(t)
			for i := range rig.ids {
				if got := rig.tickTokens(t, i); !slices.Contains(got, "target") {
					t.Fatalf("client %d initial view = %q", i, got)
				}
			}
			// A normal exit can populate the shared frame cache before the
			// orphan exit. Both orders must yield the same deletion revision.
			s.RemoveFOI(rig.ids[orphan])
			if mode == "space-transition" {
				s.SetSessionSpace(rig.ids[orphan], 3)
			} else {
				for _, sid := range rig.ids {
					s.AssignFOI(sid, 3, 5, 1)
				}
			}
			s.DeleteEntity(1) // Trigger OnUpdates after the exits have been planned.
			s.OnUpdates(func([][]byte) { s.DeleteEntity(2) })
			rig.tick(t)
			s.OnUpdates(nil)
			for i := range rig.ids {
				got := rig.tickTokens(t, i)
				want := []string{"far", "removed:1@1", "removed:2@21"}
				if mode == "space-transition" {
					want = []string{"removed:1@1", "removed:2@21", "changed:3:1", "settled:1"}
				}
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("client %d exit = %q, want %q", i, got, want)
				}
			}
			rig.tick(t)
			for i := range rig.ids {
				if got := rig.tickTokens(t, i); len(got) != 0 {
					t.Errorf("client %d received extra frames %q", i, got)
				}
			}
		})
	}
}

func TestCallbackDeletionWithReusedID(t *testing.T) {
	for _, mode := range []string{"filtered", "hidden-replacement", "interest", "spaced"} {
		t.Run(mode, func(t *testing.T) {
			interest := mode == "interest" || mode == "spaced"
			rig := newSpaceTestRig(t, interest, 1)
			s, sid := rig.srv, rig.ids[0]
			s.SetRemovalSerializer(revisionRemovalToken)
			var space SpaceID
			if mode == "spaced" {
				space = 3
			}
			anchor := &interestTickEntity{id: 1, full: []byte("anchor")}
			if err := s.CreateEntityIn(space, anchor); err != nil {
				t.Fatal(err)
			}
			if err := s.CreateEntityIn(space, &interestTickEntity{id: 2, full: []byte("old"), revision: 20}); err != nil {
				t.Fatal(err)
			}
			if interest {
				s.AssignFOI(sid, 1, 5, 1)
			} else {
				s.SetEntityVisibilityGroup(1, "party")
				s.JoinVisibilityGroup(sid, "party")
			}
			rig.tick(t)
			if got := rig.tickTokens(t, 0); !slices.Contains(got, "old") {
				t.Fatalf("initial view = %q", got)
			}
			anchor.flush = []byte("trigger")
			s.OnUpdates(func([][]byte) {
				s.DeleteEntity(2)
				if err := s.CreateEntityIn(space, &interestTickEntity{id: 2, full: []byte("new")}); err != nil {
					t.Fatal(err)
				}
				if mode == "hidden-replacement" {
					s.SetEntityVisibilityGroup(2, "private")
				} else {
					s.DeleteEntity(2)
				}
			})
			rig.tick(t)
			anchor.flush = nil
			got := rig.tickTokens(t, 0)
			// Interest has already computed this pass's diff. It resolves
			// the exit from the next flush, while broadcast resolves it now.
			want := []string{"trigger", "removed:2@21"}
			var updates [][]byte
			s.OnUpdates(func(batch [][]byte) { updates = batch })
			rig.tick(t)
			s.OnUpdates(nil)
			next := rig.tickTokens(t, 0)
			if interest {
				got = append(got, next...)
			} else if len(next) != 0 {
				t.Errorf("duplicate exit or leaked replacement = %q", next)
			}
			if !slices.Equal(got, want) {
				t.Errorf("delivered = %q, want %q", got, want)
			}
			wantUpdates := []string{"new", "removed:2@21", "removed:2@1"}
			if mode == "hidden-replacement" {
				wantUpdates = wantUpdates[:2]
				rig.tick(t)
				if got := rig.tickTokens(t, 0); len(got) != 0 {
					t.Errorf("private replacement became visible: %q", got)
				}
			}
			if !slices.EqualFunc(updates, wantUpdates, func(b []byte, want string) bool { return string(b) == want }) {
				t.Errorf("next callback = %q, want %q", updates, wantUpdates)
			}
			assertInterestScratchCleared(t, s)
		})
	}
}

func TestReusedIDVisibilityCleanup(t *testing.T) {
	for _, group := range []string{"", "old", "new"} {
		t.Run("replacement-"+cmp.Or(group, "public"), func(t *testing.T) {
			rig := newSpaceTestRig(t, false, 1)
			s := rig.srv
			if err := s.CreateEntity(&interestTickEntity{id: 1, full: []byte("original")}); err != nil {
				t.Fatal(err)
			}
			s.SetEntityVisibilityGroup(1, "old")
			rig.tick(t)
			s.DeleteEntity(1)
			if err := s.CreateEntity(&interestTickEntity{id: 1, full: []byte("replacement")}); err != nil {
				t.Fatal(err)
			}
			if group != "" {
				s.SetEntityVisibilityGroup(1, group)
			}
			rig.tick(t)
			if got := s.visibility.EntityGroup(1); got != group {
				t.Fatalf("group after cleanup = %q, want %q", got, group)
			}
			s.DeleteEntity(1)
			rig.tick(t)
			if s.visibility.HasGroupedEntities() || len(s.retiredGroups) != 0 {
				t.Fatal("group survived replacement deletion")
			}
		})
	}
}

func TestFrozenRemovalSurvivesIDReuse(t *testing.T) {
	for _, mode := range []string{"live", "removed-now", "removed-earlier"} {
		t.Run(mode, func(t *testing.T) {
			rig := newSpaceTestRig(t, true, 1)
			s, sid := rig.srv, rig.ids[0]
			s.SetRemovalSerializer(revisionRemovalToken)
			if err := s.CreateEntity(&interestTickEntity{id: 1, full: []byte("old"), revision: 20}); err != nil {
				t.Fatal(err)
			}
			s.AssignFOI(sid, 1, 5, 1)
			rig.tick(t)
			if got := rig.tickTokens(t, 0); !slices.Equal(got, []string{"old"}) {
				t.Fatalf("initial view = %q", got)
			}
			s.RemoveFOI(sid)
			s.DeleteEntity(1)
			rig.tick(t)
			if err := s.CreateEntity(&interestTickEntity{id: 1, full: []byte("new")}); err != nil {
				t.Fatal(err)
			}
			if mode != "live" {
				s.DeleteEntity(1)
			}
			if mode == "removed-earlier" {
				rig.tick(t)
			}
			s.SetSessionSpace(sid, 3)
			rig.tick(t)
			if got := rig.tickTokens(t, 0); !slices.Equal(got, []string{"removed:1@21", "changed:3:1", "settled:1"}) {
				t.Fatalf("old view exit = %q", got)
			}
		})
	}
}

func TestDeletionDuringUpdatesKeepsRemovalSnapshot(t *testing.T) {
	for _, mode := range []string{"filtered", "interest", "spaced"} {
		t.Run(mode, func(t *testing.T) {
			rig := newSpaceTestRig(t, mode != "filtered", 1)
			s, sid, client := rig.srv, rig.ids[0], rig.conns[0]
			var serialized, observed []RemovedEntity
			s.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) {
				serialized = append(serialized, RemovedEntity{ID: id, Revision: rev})
				return revisionRemovalToken(id, rev)
			})
			s.ObserveReplication(func(f ReplicationFrame) { observed = append(observed, f.Removed...) })
			var space SpaceID
			if mode == "spaced" {
				space = 3
			}
			if rig.interestMode {
				if err := s.CreateEntityIn(space, &interestTickEntity{id: 3, full: []byte("anchor")}); err != nil {
					t.Fatal(err)
				}
				s.AssignFOI(sid, 3, 10, 1)
			}
			s.JoinVisibilityGroup(sid, "party")
			for _, id := range []int64{1, 2} {
				e := &interestTickEntity{id: id, revision: 10 * uint64(id), full: fmt.Appendf(nil, "spawn:%d", id)}
				if err := s.CreateEntityIn(space, e); err != nil {
					t.Fatal(err)
				}
				s.SetEntityVisibilityGroup(id, "party")
			}
			rig.tick(t)
			if got := readSpaceTokens(t, client); !slices.Contains(got, "spawn:1") || !slices.Contains(got, "spawn:2") {
				t.Fatalf("initial spawns = %q", got)
			}
			s.DeleteEntity(1)
			s.OnUpdates(func([][]byte) { s.DeleteEntity(2) })
			rig.tick(t)
			s.OnUpdates(nil)
			want := []RemovedEntity{{ID: 1, Revision: 11}, {ID: 2, Revision: 21}}
			if !slices.Equal(observed, want[:1]) {
				t.Fatalf("first flush observer received %+v", observed)
			}
			// Filtered broadcast reads the live set after OnUpdates. Interest
			// has already decided this tick's exits before calling OnUpdates.
			first := []string{"removed:1@11"}
			if !rig.interestMode {
				first = append(first, "removed:2@21")
			}
			got := readSpaceTokens(t, client)
			slices.Sort(got)
			if !slices.Equal(got, first) {
				t.Fatalf("first deletion = %q, want %q", got, first)
			}
			if s.visibility.EntityGroup(1) != "" || s.visibility.EntityGroup(2) != "party" {
				t.Errorf("wrong visibility cleanup after first deletion")
			}
			rig.tick(t)
			wantSerialized := want
			if rig.interestMode {
				if got := readSpaceTokens(t, client); !slices.Equal(got, []string{"removed:2@21"}) {
					t.Fatalf("callback deletion = %q", got)
				}
			} else {
				if got := rig.tickTokens(t, 0); len(got) != 0 {
					t.Fatalf("duplicate callback deletion = %q", got)
				}
				// The second flush still serializes the removal for the update batch.
				wantSerialized = append(wantSerialized, want[1])
			}
			if !slices.Equal(observed, want) || !slices.Equal(serialized, wantSerialized) || s.visibility.HasGroupedEntities() {
				t.Fatalf("removals observed %+v serialized %+v, want %+v and %+v", observed, serialized, want, wantSerialized)
			}
		})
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

func TestInterestReplacementResendsFullState(t *testing.T) {
	rig := newSpaceTestRig(t, true, 1)
	s := rig.srv
	if err := s.CreateEntity(&interestTickEntity{id: 1, full: []byte("anchor")}); err != nil {
		t.Fatal(err)
	}
	s.AssignFOI(rig.ids[0], 1, 10, 2)
	if err := s.CreateEntity(&interestTickEntity{id: 2, x: 9, full: []byte("old")}); err != nil {
		t.Fatal(err)
	}
	rig.tick(t)
	if got := readSpaceTokens(t, rig.conns[0]); !slices.Contains(got, "old") {
		t.Fatalf("initial spawn = %q", got)
	}
	// Inside the exit margin, only an existing member can see this replacement.
	s.DeleteEntity(2)
	if err := s.CreateEntity(&interestTickEntity{id: 2, x: 11, full: []byte("replacement")}); err != nil {
		t.Fatal(err)
	}
	rig.tick(t)
	if got := readSpaceTokens(t, rig.conns[0]); !slices.Equal(got, []string{"replacement"}) {
		t.Fatalf("same-ID replacement = %q", got)
	}
}

func TestArenaOrphanRemovalRevision(t *testing.T) {
	for _, lane := range []StateUpdateLane{StateUpdateLaneStream, StateUpdateLaneDatagram} {
		t.Run(string(lane), func(t *testing.T) {
			s, _, stream, sid := replicationTestPeerWith(t, ServerConfig{CellSize: 8, StateUpdateLane: lane})
			s.SetRemovalSerializer(revisionRemovalToken)
			for _, e := range []*interestTickEntity{
				{id: 1, full: []byte("spawn"), revision: 17},
				{id: 2, x: 30, full: []byte("new-anchor")},
			} {
				if err := s.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
			}
			s.AssignFOI(sid, 1, 5, 1)
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			if got := decodeServerTokens(t, mustReadReliableFrame(t, stream)); !slices.Equal(got, []string{"spawn"}) {
				t.Fatalf("initial spawn = %q", got)
			}
			// Model the interval between computing the diff and flushing the registry.
			s.interest.UpdateGrid(s.reg)
			s.diffArena.NeedStayedIDs = s.usesDatagramStateUpdates()
			s.interest.ComputeDiffsInto(&s.diffArena, nil)
			s.RemoveFOI(sid)
			s.DeleteEntity(1)
			if err := s.deliverInterestArenaTick(nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if got := s.foiOrphanKnown[sid][1]; got != 18 {
				t.Fatalf("recorded revision %d, want 18", got)
			}
			assertInterestScratchCleared(t, s)
			s.AssignFOI(sid, 2, 5, 1)
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			got := decodeServerTokens(t, mustReadReliableFrame(t, stream))
			got = append(got, decodeServerTokens(t, mustReadReliableFrame(t, stream))...)
			if !slices.Equal(got, []string{"new-anchor", "removed:1@18"}) {
				t.Fatalf("reassigned client received %q", got)
			}
		})
	}
}

func assertInterestScratchCleared(t *testing.T, s *Server) {
	t.Helper()
	for _, entry := range s.sessionEntries[:cap(s.sessionEntries)] {
		if entry.Session != nil {
			t.Fatal("session reference retained")
		}
	}
	for _, span := range s.diffArena.Sessions[:cap(s.diffArena.Sessions)] {
		if span.StayedDirect != nil {
			t.Fatal("borrowed slots retained")
		}
	}
	sc := &s.replicationScratch
	for _, data := range sc.removalData[:cap(sc.removalData)] {
		if data != nil {
			t.Fatal("callback removal payload retained")
		}
	}
	for _, f := range sc.streamFrames[:cap(sc.streamFrames)] {
		if f != nil {
			t.Fatal("stream frame retained")
		}
	}
	for _, p := range sc.eventualPrepared[:cap(sc.eventualPrepared)] {
		if p.frame.datagram != nil || p.frame.stream != nil {
			t.Fatal("prepared datagram or stream fallback retained")
		}
	}
	for _, f := range s.eventualScratch.streamFrames[:cap(s.eventualScratch.streamFrames)] {
		if f != nil {
			t.Fatal("eventual stream fallback frame retained")
		}
	}
	if len(s.eventualCache.frames) != 0 {
		t.Error("eventual tick cache retained")
	}
	if len(sc.spawnData)+len(sc.deltaData)+len(sc.removalData)+len(sc.wrappedFull)+
		len(sc.wrappedDeltas)+len(sc.wrappedRemovals)+len(sc.wrappedPublicFull)+
		len(sc.wrappedPublicDelta)+len(sc.eventualChanges)+len(sc.eventualFrames) != 0 {
		t.Error("cached replication data retained")
	}
}

func requireOversizedReliableFrame(t *testing.T, err error, payload []byte) {
	t.Helper()
	want := fmt.Sprintf("reliable message size %d exceeds max reliable message %d", len(WrapEntityUpdate(payload)), netwire.MaxReliableMessageBytes)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("send error = %v, want %q", err, want)
	}
}

func TestFailedInterestPassLeavesOrphanRevisionUnchanged(t *testing.T) {
	rig := newSpaceTestRig(t, true, 2)
	s := rig.srv
	anchor := &interestTickEntity{id: 1, full: []byte("anchor")}
	if err := s.CreateEntity(anchor); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateEntity(&interestTickEntity{id: 2, full: []byte("target"), revision: 20}); err != nil {
		t.Fatal(err)
	}
	for _, sid := range rig.ids {
		s.AssignFOI(sid, 1, 5, 1)
	}
	rig.tick(t)
	for i := range rig.ids {
		if got := rig.tickTokens(t, i); !slices.Contains(got, "target") {
			t.Fatalf("initial view = %q", got)
		}
	}
	s.RemoveFOI(rig.ids[0])
	s.DeleteEntity(2)
	anchor.flush = make([]byte, netwire.MaxReliableMessageBytes+1)
	requireOversizedReliableFrame(t, rig.run(), anchor.flush)
	if rev, ok := s.foiOrphanKnown[rig.ids[0]][2]; !ok || rev != 0 {
		t.Fatalf("failed delivery changed orphan revision to %d, present=%v", rev, ok)
	}
	assertInterestScratchCleared(t, s)
}

func TestWebTransportInterestScratchLifetime(t *testing.T) {
	s, peer, stream, sid := replicationTestPeerWith(t, ServerConfig{CellSize: 8, StateUpdateLane: StateUpdateLaneDatagram})
	e := &replicationContractEntity{interestTickEntity: interestTickEntity{id: 1, full: []byte("anchor"), revision: 1}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	s.AssignFOI(sid, 1, 5, 1)
	if err := s.runInterestTick(); err != nil {
		t.Fatal(err)
	}
	_ = mustReadReliableFrame(t, stream)
	e.flush = []byte("compact-delta")
	e.revision++
	if err := s.runInterestTick(); err != nil {
		t.Fatal(err)
	}
	if len(s.slotCompactHot) == 0 {
		t.Fatal("compact arena path was not exercised")
	}
	assertInterestScratchCleared(t, s)
	if got := receiveReplicationDatagram(t, peer); !bytes.Contains(got, e.flush) {
		t.Fatalf("datagram lost delta: %q", got)
	}
	// Also exercise the callback prepared-frame path and verify scratch cleanup.
	s.OnUpdates(func([][]byte) {})
	e.revision++
	if err := s.runInterestTick(); err != nil {
		t.Fatal(err)
	}
	s.OnUpdates(nil)
	if cap(s.replicationScratch.eventualPrepared) == 0 {
		t.Fatal("prepared frame path was not exercised")
	}
	assertInterestScratchCleared(t, s)
	if got := receiveReplicationDatagram(t, peer); !bytes.Contains(got, e.flush) {
		t.Fatalf("callback datagram lost delta: %q", got)
	}
	// A simultaneous oversized spawn fails the stream send after preparing
	// the next stayed delta, before datagrams can be submitted.
	e.revision++
	oversized := make([]byte, netwire.MaxReliableMessageBytes+1)
	if err := s.CreateEntity(&interestTickEntity{id: 2, full: oversized}); err != nil {
		t.Fatal(err)
	}
	requireOversizedReliableFrame(t, s.runInterestTick(), oversized)
	assertInterestScratchCleared(t, s)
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
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			assertInterestScratchCleared(t, s)
			b.CloseNow()
			waitForSessionIDs(t, s, 1)
			e.flush = []byte("change")
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
			assertInterestScratchCleared(t, s)
			// Oversized deltas fail during delivery, after session snapshots are borrowed.
			e.flush = make([]byte, netwire.MaxReliableMessageBytes+1)
			requireOversizedReliableFrame(t, s.runInterestTick(), e.flush)
			assertInterestScratchCleared(t, s)
			if cap(s.sessionEntries) < 2 || cap(s.replicationScratch.streamFrames) < 2 {
				t.Error("scratch storage was discarded")
			}
		})
	}
}
