package golem

import (
	"bytes"
	"testing"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

func (t *eventualStateTracker) applyFeedback(feedback []golemnet.EventualStateDelivery, isLive func(int64) bool) {
	for _, f := range feedback {
		t.applySingleFeedback(f, nil, isLive, nil)
	}
}

type maskAwareEventualEntity struct {
	id            int64
	lastFlushMask uint64
	delta         []byte
	full          []byte
	deltaCalls    int
	fullCalls     int
	flushCalls    int
}

func (e *maskAwareEventualEntity) EntityID() int64              { return e.id }
func (e *maskAwareEventualEntity) TypeName() string             { return "mask-aware-eventual-test" }
func (e *maskAwareEventualEntity) Position() (float32, float32) { return 0, 0 }
func (e *maskAwareEventualEntity) IsGlobal() bool               { return false }
func (e *maskAwareEventualEntity) FlushUpdate() ([]byte, error) {
	e.flushCalls++
	return e.delta, nil
}
func (e *maskAwareEventualEntity) FullUpdate() ([]byte, error) {
	e.fullCalls++
	return e.full, nil
}
func (e *maskAwareEventualEntity) LastFlushMask() uint64 { return e.lastFlushMask }
func (e *maskAwareEventualEntity) MarshalDeltaMask(mask uint64) ([]byte, error) {
	e.deltaCalls++
	return append([]byte(nil), e.delta...), nil
}

func TestInFlightStorageUnderInterestChurn(t *testing.T) {
	for _, mode := range []string{"exit", "partial", "out-of-order", "overwrite"} {
		t.Run(mode, func(t *testing.T) {
			var tracker eventualStateTracker
			anchor := eventualStateChange{id: 1, mask: 1}
			tracker.markSent(1, []eventualStateChange{anchor})
			var capacity int
			for i := uint64(2); i < 100002; i++ {
				current := eventualStateChange{id: int64(i%2 + 2), mask: 1 << (i % 32)}
				token := i
				switch mode {
				case "exit":
					tracker.markSent(i, []eventualStateChange{current})
					tracker.clearEntity(anchor.id)
					tracker.applySingleFeedback(golemnet.EventualStateDelivery{Token: i - 1, Delivered: i%2 == 0}, nil, nil, nil)
					anchor = current
				case "partial":
					tracker.markSent(i, []eventualStateChange{anchor, current})
					tracker.clearEntity(current.id)
					tracker.applySingleFeedback(golemnet.EventualStateDelivery{Token: i, Delivered: true}, nil, nil, nil)
					token = 1
				case "out-of-order":
					tracker.markSent(i, []eventualStateChange{current})
					tracker.applySingleFeedback(golemnet.EventualStateDelivery{Token: i, Delivered: true}, nil, nil, nil)
					token = 1
				case "overwrite":
					token = 1
					tracker.markSent(token, []eventualStateChange{current})
					anchor = current
				}
				got, ok := tracker.inFlightChangesForToken(token)
				if !ok || len(got) != 1 || got[0] != anchor || tracker.inFlightCount() != 1 || tracker.hasDirty() {
					t.Fatalf("iteration %d: unexpected in-flight changes %v, dirty %v", i, got, tracker.dirtySet)
				}
				if i == 64 {
					capacity = cap(tracker.inFlightBuf)
				}
			}
			if got := cap(tracker.inFlightBuf); got != capacity {
				t.Fatalf("capacity grew from %d to %d with one surviving change", capacity, got)
			}
		})
	}
}

func eventualFullChanges(ids ...int64) []eventualStateChange {
	changes := make([]eventualStateChange, len(ids))
	for i, id := range ids {
		changes[i] = eventualStateChange{id: id, full: true}
	}
	return changes
}

func TestEventualStateTrackerRequeuesLostEntities(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markDirty([]int64{3, 1})
	if got := tracker.dirtyIDs(); len(got) != 2 || got[0] != 3 || got[1] != 1 {
		t.Fatalf("dirtyIDs = %v, want insertion order [3 1]", got)
	}

	tracker.markSent(42, eventualFullChanges(1, 3))
	if got := tracker.dirtyIDs(); len(got) != 0 {
		t.Fatalf("dirtyIDs after markSent = %v, want empty", got)
	}

	tracker.applyFeedback([]golemnet.EventualStateDelivery{{Token: 42, Delivered: false}}, func(int64) bool { return true })
	if got := tracker.dirtyIDs(); len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Fatalf("dirtyIDs after loss = %v, want requeue order [1 3]", got)
	}
}

func TestEventualStateTrackerSuppressesDuplicateDirtyIDs(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markDirty([]int64{2, 1, 2, 1, 3})

	if got := tracker.dirtyIDs(); len(got) != 3 || got[0] != 2 || got[1] != 1 || got[2] != 3 {
		t.Fatalf("dirtyIDs = %v, want unique insertion order [2 1 3]", got)
	}
}

func TestEventualStateTrackerReaddsClearedIDOnce(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markDirty([]int64{1, 2})
	tracker.markSent(1, eventualFullChanges(2))
	tracker.markDirty([]int64{2})

	if got := tracker.dirtyIDs(); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("dirtyIDs after readd = %v, want [1 2]", got)
	}
}

func TestEventualStateTrackerCompactsStaleDirtyQueue(t *testing.T) {
	tracker := newEventualStateTracker()
	var ids []int64
	for id := int64(1); id <= 80; id++ {
		ids = append(ids, id)
	}
	tracker.markDirty(ids)
	tracker.markSent(1, eventualFullChanges(ids[:70]...))

	got := tracker.dirtyIDs()
	if len(got) != 10 || got[0] != 71 || got[9] != 80 {
		t.Fatalf("dirtyIDs before compaction = %v, want [71..80]", got)
	}
	tracker.compactDirtyQueue()
	if len(tracker.dirtyQueue) != 10 {
		t.Fatalf("dirtyQueue len after compaction = %d, want 10", len(tracker.dirtyQueue))
	}
	if got := tracker.dirtyIDs(); len(got) != 10 || got[0] != 71 || got[9] != 80 {
		t.Fatalf("dirtyIDs after compaction = %v, want [71..80]", got)
	}
}

func TestEventualStateTrackerClearsAckedEntities(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markDirty([]int64{5})
	tracker.markSent(8, eventualFullChanges(5))
	tracker.applyFeedback([]golemnet.EventualStateDelivery{{Token: 8, Delivered: true}}, func(int64) bool { return true })

	if got := tracker.dirtyIDs(); len(got) != 0 {
		t.Fatalf("dirtyIDs after ack = %v, want empty", got)
	}
	if len(tracker.inFlight) != 0 {
		t.Fatalf("inFlight len = %d, want 0", len(tracker.inFlight))
	}
}

func TestEventualStateTrackerReusesAckedInFlightSlice(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markSent(1, []eventualStateChange{{id: 1, mask: 0b001}, {id: 2, mask: 0b010}})
	firstCap := cap(tracker.inFlightBuf)
	tracker.applyFeedback([]golemnet.EventualStateDelivery{{Token: 1, Delivered: true}}, func(int64) bool { return true })
	if tracker.inFlightCount() != 0 {
		t.Fatalf("inFlightCount = %d, want 0", tracker.inFlightCount())
	}

	tracker.markSent(2, []eventualStateChange{{id: 3, mask: 0b100}})
	second, ok := tracker.inFlightChangesForToken(2)
	if !ok || len(second) != 1 || second[0].id != 3 {
		t.Fatalf("reused in-flight changes = %+v ok=%v, want id 3", second, ok)
	}
	if cap(tracker.inFlightBuf) != firstCap {
		t.Fatalf("inFlightBuf cap = %d, want %d", cap(tracker.inFlightBuf), firstCap)
	}
}

func TestEventualStateTrackerSkipsRemovedEntitiesOnLoss(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markDirty([]int64{5})
	tracker.markSent(8, eventualFullChanges(5))
	tracker.applyFeedback([]golemnet.EventualStateDelivery{{Token: 8, Delivered: false}}, func(int64) bool { return false })

	if got := tracker.dirtyIDs(); len(got) != 0 {
		t.Fatalf("dirtyIDs after removed loss = %v, want empty", got)
	}
	if tracker.inFlightCount() != 0 || len(tracker.inFlightBuf) != 0 {
		t.Fatalf("inFlight not reset after loss: count=%d bufLen=%d", tracker.inFlightCount(), len(tracker.inFlightBuf))
	}
}

func TestEventualStateTrackerMergesDirtyMasks(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markDirtyMask(7, 0b001)
	tracker.markDirtyMask(7, 0b100)

	changes := tracker.dirtyChangesInto(nil)
	if len(changes) != 1 {
		t.Fatalf("dirty changes len = %d, want 1", len(changes))
	}
	if got, want := changes[0].mask, uint64(0b101); got != want {
		t.Fatalf("dirty mask = %03b, want %03b", got, want)
	}
}

func TestEventualFullMergeRetainsPublicAcrossLoss(t *testing.T) {
	for _, changes := range [][]eventualStateChange{
		{{id: 1, mask: 4, public: true}, {id: 1, full: true}, {id: 1, mask: 2}},
		{{id: 1, full: true}, {id: 1, mask: 4, public: true}, {id: 1, mask: 2}},
	} {
		tracker := newEventualStateTracker()
		for _, ch := range changes {
			tracker.markDirtyChange(ch)
		}
		want := eventualStateChange{id: 1, full: true, public: true}
		if got := tracker.dirtyChangesInto(nil); len(got) != 1 || got[0] != want {
			t.Fatalf("public full was weakened by merging: %+v", got)
		}
		tracker.markSent(1, []eventualStateChange{want})
		tracker.markDirtyMask(1, 8)
		tracker.applyFeedback([]golemnet.EventualStateDelivery{{Token: 1, Delivered: false}}, nil)
		if got := tracker.dirtyChangesInto(nil); len(got) != 1 || got[0] != want {
			t.Fatalf("loss retry lost full/public state: %+v", got)
		}
		tracker.clearEntity(1)
		tracker.markDirtyFull(1)
		if tracker.dirtySet[1].public {
			t.Fatal("ownership clear did not reset recipient state")
		}
	}
}

func TestEventualStateTrackerLossRequeuesRemainingMask(t *testing.T) {
	tracker := newEventualStateTracker()
	old := []eventualStateChange{{id: 1, mask: 0b111}}
	newer := []eventualStateChange{{id: 1, mask: 0b010}}
	tracker.markDirtyChange(old[0])
	tracker.markSent(10, old)
	tracker.markDirtyChange(newer[0])
	tracker.markSent(11, newer)

	tracker.applyFeedback([]golemnet.EventualStateDelivery{{Token: 10, Delivered: false}}, func(int64) bool { return true })

	changes := tracker.dirtyChangesInto(nil)
	if len(changes) != 1 {
		t.Fatalf("dirty changes len = %d, want 1", len(changes))
	}
	if got, want := changes[0].mask, uint64(0b101); got != want {
		t.Fatalf("requeued mask = %03b, want %03b", got, want)
	}
}

func TestEventualStateTrackerClearEntityRemovesDirtyAndInFlight(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markDirtyMask(1, 0b001)
	tracker.markDirtyMask(2, 0b010)
	tracker.markSent(10, []eventualStateChange{{id: 2, mask: 0b010}})
	tracker.clearEntity(2)

	if got := tracker.dirtyIDs(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("dirty IDs = %v, want [1]", got)
	}
	if tracker.inFlightCount() != 0 {
		t.Fatalf("inFlightCount = %d, want 0", tracker.inFlightCount())
	}
	if len(tracker.inFlightBuf) != 0 {
		t.Fatalf("inFlightBuf len = %d, want 0", len(tracker.inFlightBuf))
	}
}

func TestEventualStateTrackerClearEntityKeepsPartialInFlightSlice(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markSent(10, []eventualStateChange{
		{id: 1, mask: 0b001},
		{id: 2, mask: 0b010},
		{id: 3, mask: 0b100},
	})
	beforeCap := cap(tracker.inFlightBuf)
	tracker.clearEntity(2)

	changes, ok := tracker.inFlightChangesForToken(10)
	if !ok || len(changes) != 2 {
		t.Fatalf("in-flight len = %d ok=%v, want 2", len(changes), ok)
	}
	if changes[0].id != 1 || changes[1].id != 3 {
		t.Fatalf("in-flight changes = %+v, want ids [1 3]", changes)
	}
	if cap(tracker.inFlightBuf) != beforeCap {
		t.Fatalf("inFlightBuf cap = %d, want %d", cap(tracker.inFlightBuf), beforeCap)
	}
}

func TestEventualStateFrameUsesMaskAwareDelta(t *testing.T) {
	srv := NewServer(ServerConfig{})
	entity := &maskAwareEventualEntity{
		id:            1,
		lastFlushMask: 0b101,
		delta:         []byte("selected-current-delta"),
		full:          []byte("full-state"),
	}
	if err := srv.CreateEntity(entity); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	change := srv.eventualChangeForDelta(entity.id)
	if change.full {
		t.Fatal("eventualChangeForDelta selected full state, want mask-aware delta")
	}
	if got, want := change.mask, entity.lastFlushMask; got != want {
		t.Fatalf("eventual mask = %b, want %b", got, want)
	}

	frame, live, err := newEventualStateTickCache().frame(srv, change)
	if err != nil {
		t.Fatalf("frame: %v", err)
	}
	if !live {
		t.Fatal("frame live = false, want true")
	}
	payloads := decodeWrappedEntityBatch(t, frame.stream)
	if len(payloads) != 1 {
		t.Fatalf("wrapped payload count = %d, want 1", len(payloads))
	}
	if !bytes.Equal(payloads[0], entity.delta) {
		t.Fatalf("eventual payload = %q, want %q", payloads[0], entity.delta)
	}
	if entity.deltaCalls != 1 {
		t.Fatalf("delta calls = %d, want 1", entity.deltaCalls)
	}
	if entity.fullCalls != 0 {
		t.Fatalf("full calls = %d, want 0", entity.fullCalls)
	}
}

func TestNonEventualLanesDoNotUseMaskAwareDeltaAPI(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  ServerConfig
	}{
		{name: "stream", cfg: ServerConfig{StateUpdateLane: StateUpdateLaneStream}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(tc.cfg)
			entity := &maskAwareEventualEntity{
				id:            1,
				lastFlushMask: 0b001,
				delta:         []byte("flush-delta"),
				full:          []byte("full-state"),
			}
			if err := srv.CreateEntity(entity); err != nil {
				t.Fatalf("CreateEntity: %v", err)
			}
			if err := srv.runBroadcastTick(); err != nil {
				t.Fatalf("runBroadcastTick spawn: %v", err)
			}
			if entity.deltaCalls != 0 {
				t.Fatalf("delta mask calls after spawn = %d, want 0", entity.deltaCalls)
			}
			if err := srv.runBroadcastTick(); err != nil {
				t.Fatalf("runBroadcastTick delta: %v", err)
			}
			if entity.flushCalls == 0 {
				t.Fatal("FlushUpdate was not called")
			}
			if entity.deltaCalls != 0 {
				t.Fatalf("delta mask calls = %d, want 0", entity.deltaCalls)
			}
		})
	}
}

func TestEventualStateTrackerGatedChangesBecomeDirtyOnRelease(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markGated(eventualStateChange{id: 1, mask: 1})
	tracker.markGated(eventualStateChange{id: 1, mask: 4, public: true})
	tracker.markGated(eventualStateChange{id: 2, mask: 2})
	tracker.markGated(eventualStateChange{id: 3, full: true})
	tracker.markGated(eventualStateChange{id: 4, mask: 8})
	tracker.markGated(eventualStateChange{id: 5}) // empty change: ignored
	if tracker.hasDirty() {
		t.Fatal("gated changes must not be dirty before release")
	}
	tracker.clearEntity(2) // exited while gated
	tracker.releaseGated(func(id int64) bool { return id != 4 })
	if tracker.gated != nil {
		t.Fatal("release kept gated changes")
	}
	want := map[int64]eventualStateChange{
		1: {id: 1, mask: 5, public: true},
		3: {id: 3, full: true},
	}
	if len(tracker.dirtySet) != len(want) {
		t.Fatalf("dirty = %+v, want %+v", tracker.dirtySet, want)
	}
	for id, ch := range want {
		if tracker.dirtySet[id] != ch {
			t.Fatalf("dirty[%d] = %+v, want %+v", id, tracker.dirtySet[id], ch)
		}
	}
}

func TestClearEventualEntitiesLazyRemovalAcrossIDReuse(t *testing.T) {
	srv := NewServer(ServerConfig{
		Transport:       golemnet.TransportWebTransport,
		StateUpdateLane: StateUpdateLaneDatagram,
	})
	e1 := &maskAwareEventualEntity{id: 1, lastFlushMask: 0b001, delta: []byte("d1"), full: []byte("f1")}
	if err := srv.CreateEntity(e1); err != nil {
		t.Fatal(err)
	}
	tracker := srv.eventualTracker(10)
	tokOld := srv.nextEventualStateToken()
	tracker.markSent(tokOld, []eventualStateChange{{id: 1, mask: 0b001}})

	// Delete entity 1 and immediately reuse ID 1 for a replacement entity.
	srv.DeleteEntity(1)
	srv.clearEventualEntities([]int64{1})
	e2 := &maskAwareEventualEntity{id: 1, lastFlushMask: 0b010, delta: []byte("d2"), full: []byte("f2")}
	if err := srv.CreateEntity(e2); err != nil {
		t.Fatal(err)
	}
	// Loss of tokOld (sent before removal) must NOT requeue onto the replacement.
	srv.enqueueEventualStateFeedback(&Session{ID: 10}, []golemnet.EventualStateDelivery{{Token: tokOld, Delivered: false}})
	srv.applyEventualFeedbackInbox()
	if tracker.hasDirty() {
		t.Fatalf("lost pre-removal token requeued replacement entity: %+v", tracker.dirtyIDs())
	}

	// A new token sent for the replacement MUST requeue on loss.
	tokNew := srv.nextEventualStateToken()
	tracker.markSent(tokNew, []eventualStateChange{{id: 1, mask: 0b010}})
	srv.enqueueEventualStateFeedback(&Session{ID: 10}, []golemnet.EventualStateDelivery{{Token: tokNew, Delivered: false}})
	srv.applyEventualFeedbackInbox()
	if got := tracker.dirtyChangesInto(nil); len(got) != 1 || got[0].id != 1 || got[0].mask != 0b010 {
		t.Fatalf("replacement loss dirty = %+v, want id=1 mask=0b010", got)
	}

	// Removal while dirtySet/gated is populated clears dirty/gated immediately.
	tracker.markGated(eventualStateChange{id: 1, mask: 0b100})
	srv.clearEventualEntities([]int64{1})
	if tracker.hasDirty() || len(tracker.gated) != 0 {
		t.Fatalf("clearEventualEntities did not clear dirty=%v gated=%v", tracker.dirtySet, tracker.gated)
	}
	if len(srv.eventualDirtyTrackers) != 0 {
		t.Fatalf("eventualDirtyTrackers not cleaned up: %d", len(srv.eventualDirtyTrackers))
	}
}

func TestEventualStateTrackerOutOfOrderAckAndCompaction(t *testing.T) {
	tracker := newEventualStateTracker()
	for tok := uint64(1); tok <= 6; tok++ {
		tracker.markSent(tok, []eventualStateChange{{id: int64(tok), mask: 1}})
	}
	// ACK middle tokens out of order, then lose token 2, then ACK remaining.
	tracker.applyFeedback([]golemnet.EventualStateDelivery{
		{Token: 4, Delivered: true},
		{Token: 2, Delivered: false},
		{Token: 1, Delivered: true},
		{Token: 6, Delivered: true},
	}, func(int64) bool { return true })
	if got := tracker.dirtyIDs(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("dirtyIDs after out-of-order loss = %v, want [2]", got)
	}
	if tracker.inFlightCount() != 2 {
		t.Fatalf("remaining inFlightCount = %d, want 2 (tokens 3 and 5)", tracker.inFlightCount())
	}
	// Compaction preserves remaining entries cleanly.
	tracker.compactInFlight()
	if tracker.inFlightCount() != 2 {
		t.Fatalf("after compact inFlightCount = %d, want 2", tracker.inFlightCount())
	}
	if ch, ok := tracker.inFlightChangesForToken(3); !ok || len(ch) != 1 || ch[0].id != 3 {
		t.Fatalf("token 3 after compact = %+v ok=%v", ch, ok)
	}
	if ch, ok := tracker.inFlightChangesForToken(5); !ok || len(ch) != 1 || ch[0].id != 5 {
		t.Fatalf("token 5 after compact = %+v ok=%v", ch, ok)
	}
	tracker.applyFeedback([]golemnet.EventualStateDelivery{
		{Token: 3, Delivered: true},
		{Token: 5, Delivered: true},
	}, nil)
	if tracker.inFlightCount() != 0 || len(tracker.inFlightBuf) != 0 {
		t.Fatalf("expected empty tracker, count=%d buf=%d", tracker.inFlightCount(), len(tracker.inFlightBuf))
	}
}
