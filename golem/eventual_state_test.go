package golem

import (
	"bytes"
	"testing"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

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

func eventualFullChanges(ids ...int64) []eventualStateChange {
	changes := make([]eventualStateChange, len(ids))
	for i, id := range ids {
		changes[i] = eventualStateChange{id: id, full: true}
	}
	return changes
}

func TestEventualStateTrackerIndexedWindow(t *testing.T) {
	tracker := newEventualStateTracker()
	for token := uint64(1); token <= 80; token++ {
		tracker.markSent(token, eventualFullChanges(int64(token)))
	}
	// Replace one token, then mix reordering, loss, duplicate feedback
	// and entity removals that move other packets within the window.
	tracker.markSent(5, eventualFullChanges(805))
	for i := int64(2); i <= 80; i += 2 {
		tracker.clearEntity(i)
	}
	for token := uint64(79); token > 0; token-- {
		want := int64(token)
		if token == 5 {
			want = 805
		}
		i := tracker.flightPosition(token)
		if token%2 == 0 {
			if i != -1 {
				t.Fatalf("removed token %d still at %d", token, i)
			}
			continue
		}
		if i < 0 || tracker.inFlight[i].changes[0].id != want {
			t.Fatalf("wrong record at token %d", token)
		}
		f := golemnet.EventualStateDelivery{Token: token, Delivered: token != 5}
		tracker.applyFeedback([]golemnet.EventualStateDelivery{f, f}, nil)
	}
	if len(tracker.inFlight) != 0 || len(tracker.flightIndex) != 0 || len(tracker.dirtySet) != 1 || tracker.dirtySet[805].id != 805 {
		t.Fatalf("unexpected survivors: %+v", tracker)
	}
}

func TestRemovedEntityFilterKeepsCollidingAndRequeuedChanges(t *testing.T) {
	tk := newEventualStateTracker()
	s := &Server{eventualTrackers: map[int64]*eventualStateTracker{1: tk}}
	tk.markSent(1, eventualFullChanges(1, 257))
	tk.markSent(2, eventualFullChanges(513, 2))
	s.clearEventualEntities([]int64{257, 513})
	tk.applyFeedback([]golemnet.EventualStateDelivery{{Token: 1}, {Token: 2}}, nil)
	if ids := tk.dirtyIDs(); len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("surviving changes %v", ids)
	}
	tk.markGated(eventualStateChange{id: 66, mask: 1})
	s.clearEventualEntities([]int64{1, 2, 66})
	tk.releaseGated(nil)
	if tk.hasDirty() {
		t.Fatalf("cleared changes came back: %v", tk.dirtyIDs())
	}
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
	first := tracker.inFlight[tracker.flightPosition(1)].changes
	tracker.applyFeedback([]golemnet.EventualStateDelivery{{Token: 1, Delivered: true}}, func(int64) bool { return true })
	if len(tracker.inFlightFree) == 0 {
		t.Fatal("inFlightFree len = 0, want released slice")
	}

	tracker.markSent(2, []eventualStateChange{{id: 3, mask: 0b100}})
	second := tracker.inFlight[tracker.flightPosition(2)].changes
	if len(second) != 1 || second[0].id != 3 {
		t.Fatalf("reused in-flight changes = %+v, want id 3", second)
	}
	if cap(second) != cap(first) {
		t.Fatalf("reused cap = %d, want %d", cap(second), cap(first))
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
	if len(tracker.inFlightFree) == 0 {
		t.Fatal("inFlightFree len = 0, want released lost slice")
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
	if len(tracker.inFlight) != 0 {
		t.Fatalf("inFlight len = %d, want 0", len(tracker.inFlight))
	}
	if len(tracker.inFlightFree) == 0 {
		t.Fatal("inFlightFree len = 0, want released cleared slice")
	}
}

func TestEventualStateTrackerClearEntityKeepsPartialInFlightSlice(t *testing.T) {
	tracker := newEventualStateTracker()
	tracker.markSent(10, []eventualStateChange{
		{id: 1, mask: 0b001},
		{id: 2, mask: 0b010},
		{id: 3, mask: 0b100},
	})
	beforeCap := cap(tracker.inFlight[tracker.flightPosition(10)].changes)
	tracker.clearEntity(2)

	changes := tracker.inFlight[tracker.flightPosition(10)].changes
	if len(changes) != 2 {
		t.Fatalf("in-flight len = %d, want 2", len(changes))
	}
	if changes[0].id != 1 || changes[1].id != 3 {
		t.Fatalf("in-flight changes = %+v, want ids [1 3]", changes)
	}
	if cap(changes) != beforeCap {
		t.Fatalf("in-flight cap = %d, want %d", cap(changes), beforeCap)
	}
	if len(tracker.inFlightFree) != 0 {
		t.Fatalf("inFlightFree len = %d, want 0 for partial clear", len(tracker.inFlightFree))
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
