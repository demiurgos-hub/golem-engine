package snapshot

import (
	"bytes"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// revisionedEntity tracks its state with a revision like a generated entity,
// counts FullUpdate calls and returns a buffer it reuses on its next call.
type revisionedEntity struct {
	id        int64
	revision  uint64
	state     []byte
	transient bool
	buf       []byte
	calls     atomic.Int32
}

func (e *revisionedEntity) EntityID() int64              { return e.id }
func (e *revisionedEntity) TypeName() string             { return "Revisioned" }
func (e *revisionedEntity) Position() (float32, float32) { return 0, 0 }
func (e *revisionedEntity) IsGlobal() bool               { return false }
func (e *revisionedEntity) FlushUpdate() ([]byte, error) { return nil, nil }
func (e *revisionedEntity) IsPersistent() bool           { return !e.transient }
func (e *revisionedEntity) StateRevision() uint64        { return e.revision }
func (e *revisionedEntity) ReusableSnapshotRecord() bool { return true }
func (e *revisionedEntity) FullUpdate() ([]byte, error) {
	e.calls.Add(1)
	e.buf = append(e.buf[:0], byte(e.revision))
	e.buf = append(e.buf, e.state...)
	return e.buf, nil
}

func (e *revisionedEntity) set(state string) {
	e.state = []byte(state)
	e.revision++
}

// valueEntity has a StateRevision but is not a pointer (and holds a slice, so
// == would panic on it); it must be encoded every time.
type valueEntity struct {
	id    int64
	state []byte
	calls *atomic.Int32
}

func (e valueEntity) EntityID() int64              { return e.id }
func (e valueEntity) TypeName() string             { return "Value" }
func (e valueEntity) Position() (float32, float32) { return 0, 0 }
func (e valueEntity) IsGlobal() bool               { return false }
func (e valueEntity) FlushUpdate() ([]byte, error) { return nil, nil }
func (e valueEntity) StateRevision() uint64        { return 1 }
func (e valueEntity) ReusableSnapshotRecord() bool { return true }
func (e valueEntity) FullUpdate() ([]byte, error) {
	e.calls.Add(1)
	return append([]byte(nil), e.state...), nil
}

// cacheWorld is a mixed world: revisioned entities in several spaces, an
// entity without revisions, a transient one, one with empty state and a value
// entity.
type cacheWorld struct {
	revisioned []*revisionedEntity
	plain      *captureTestEntity
	value      valueEntity
	entities   []registry.IncarnatedEntity
}

func newCacheWorld(n int) *cacheWorld {
	w := &cacheWorld{plain: &captureTestEntity{id: 100_000}, value: valueEntity{id: 100_001, state: []byte("v"), calls: new(atomic.Int32)}}
	for i := 0; i < n; i++ {
		e := &revisionedEntity{id: int64(i + 1), state: []byte(fmt.Sprintf("s%d", i))}
		switch {
		case i%13 == 4:
			e.transient = true
		case i%17 == 6:
			e.state = []byte{}
		}
		w.revisioned = append(w.revisioned, e)
	}
	w.rebuild(func(i int) registry.SpaceID { return registry.SpaceID(i % 3) })
	return w
}

func (w *cacheWorld) rebuild(space func(i int) registry.SpaceID) {
	w.entities = w.entities[:0]
	for i, e := range w.revisioned {
		w.entities = append(w.entities, inc(e, space(i), uint64(e.id)))
	}
	w.entities = append(w.entities, inc(w.plain, 0, 1), inc(w.value, 2, 2))
}

// checkSame captures w through c and without a cache and requires the same
// records.
func checkSame(t *testing.T, step string, c *RecordCache, w *cacheWorld) {
	t.Helper()
	cached, err := c.Capture(w.entities, "fp")
	if err != nil {
		t.Fatalf("%s: cached capture: %v", step, err)
	}
	full, err := CaptureSpaced(spaced(w.entities), "fp")
	if err != nil {
		t.Fatalf("%s: full capture: %v", step, err)
	}
	if cached[4] != full[4] {
		t.Fatalf("%s: cached version %d, full version %d", step, cached[4], full[4])
	}
	got, err := Decode(cached, "fp")
	if err != nil {
		t.Fatalf("%s: decode cached: %v", step, err)
	}
	want, err := Decode(full, "fp")
	if err != nil {
		t.Fatalf("%s: decode full: %v", step, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: cached records differ from a full capture", step)
	}
}

// A capture through a cache equals a full capture after every kind of change:
// state changes, space moves without a revision change, removals, additions,
// an entity replaced by another with the same ID and revision, persistence
// changes and buffers reused after the capture.
func TestRecordCacheMatchesFullCapture(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%t", parallel), func(t *testing.T) {
			forceCapture(t, parallel)
			w := newCacheWorld(2000)
			c := &RecordCache{}
			checkSame(t, "first", c, w)
			checkSame(t, "unchanged", c, w)

			for i := 0; i < len(w.revisioned); i += 7 {
				w.revisioned[i].set(fmt.Sprintf("changed-%d", i))
			}
			w.plain.id = 100_002
			checkSame(t, "state changes", c, w)

			w.rebuild(func(i int) registry.SpaceID { return registry.SpaceID((i + 1) % 4) })
			checkSame(t, "space moves", c, w)

			w.rebuild(func(int) registry.SpaceID { return 0 })
			checkSame(t, "all in space 0", c, w)

			w.revisioned = w.revisioned[100:]
			w.revisioned = append(w.revisioned, &revisionedEntity{id: 50_000, state: []byte("new")})
			old := w.revisioned[10]
			w.revisioned[10] = &revisionedEntity{id: old.id, revision: old.revision, state: []byte("replacement")}
			w.revisioned[11].transient = !w.revisioned[11].transient
			w.rebuild(func(i int) registry.SpaceID { return registry.SpaceID(i % 2) })
			checkSame(t, "removed, added, replaced", c, w)

			for _, e := range w.revisioned {
				for j := range e.buf {
					e.buf[j] = 0xff
				}
			}
			checkSame(t, "buffers reused", c, w)
		})
	}
}

// Unchanged revisioned entities are not encoded again; changed ones, entities
// without a revision and non-pointer entities are.
func TestRecordCacheReusesUnchangedState(t *testing.T) {
	w := newCacheWorld(50)
	c := &RecordCache{}
	if _, err := c.Capture(w.entities, "fp"); err != nil {
		t.Fatal(err)
	}
	for _, e := range w.revisioned {
		e.calls.Store(0)
	}
	w.value.calls.Store(0)
	changed := w.revisioned[3]
	changed.set("x")
	if _, err := c.Capture(w.entities, "fp"); err != nil {
		t.Fatal(err)
	}
	for _, e := range w.revisioned {
		want := int32(0)
		if e == changed {
			want = 1
		}
		if got := e.calls.Load(); got != want && !e.transient {
			t.Fatalf("entity %d encoded %d times, want %d", e.id, got, want)
		}
	}
	if got := w.value.calls.Load(); got != 1 {
		t.Fatalf("value entity encoded %d times, want 1", got)
	}
	if len(c.entries) != countCachable(w) {
		t.Fatalf("cache holds %d entries, want %d", len(c.entries), countCachable(w))
	}
}

func countCachable(w *cacheWorld) int {
	n := 0
	for _, e := range w.revisioned {
		if !e.transient {
			n++
		}
	}
	return n
}

// The cache drops entities a capture no longer sees, and keeps nothing after
// a failed capture changes.
func TestRecordCacheDropsRemovedEntities(t *testing.T) {
	w := newCacheWorld(40)
	c := &RecordCache{}
	if _, err := c.Capture(w.entities, "fp"); err != nil {
		t.Fatal(err)
	}
	w.revisioned = w.revisioned[:10]
	w.rebuild(func(int) registry.SpaceID { return 0 })
	if _, err := c.Capture(w.entities, "fp"); err != nil {
		t.Fatal(err)
	}
	if len(c.entries) != countCachable(w) {
		t.Fatalf("cache holds %d entries, want %d", len(c.entries), countCachable(w))
	}
	failing := append(w.entities, inc(&captureTestEntity{id: 900, fail: true}, 0, 900))
	if _, err := c.Capture(failing, "fp"); err == nil {
		t.Fatal("capture with a failing entity succeeded")
	}
	if _, err := c.Capture(nil, "fp"); err != nil {
		t.Fatal(err)
	}
	if len(c.entries) != 0 {
		t.Fatalf("cache holds %d entries after an empty capture", len(c.entries))
	}
	for i := range c.meta[:cap(c.meta)] {
		if c.meta[:cap(c.meta)][i] != (cacheSlot{}) {
			t.Fatal("scratch keeps entity references after a capture")
		}
	}
}

// Captures through one cache from several goroutines run one at a time.
func TestRecordCacheConcurrentCaptures(t *testing.T) {
	w := newCacheWorld(300)
	c := &RecordCache{}
	want, err := CaptureSpaced(spaced(w.entities), "fp")
	if err != nil {
		t.Fatal(err)
	}
	wantRecords, _ := Decode(want, "fp")
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				data, err := c.Capture(w.entities, "fp")
				if err != nil {
					t.Error(err)
					return
				}
				if got, _ := Decode(data, "fp"); !reflect.DeepEqual(got, wantRecords) {
					t.Error("concurrent cached capture differs")
					return
				}
			}
		}()
	}
	wg.Wait()
}

// aliasedEntity has a StateRevision but does not opt in to reuse: its state
// is a map the caller keeps and changes without a new revision, like a
// generated entity with a dict var built from the caller's map.
type aliasedEntity struct {
	id     int64
	scores map[string]byte
}

func (e *aliasedEntity) EntityID() int64              { return e.id }
func (e *aliasedEntity) TypeName() string             { return "Aliased" }
func (e *aliasedEntity) Position() (float32, float32) { return 0, 0 }
func (e *aliasedEntity) IsGlobal() bool               { return false }
func (e *aliasedEntity) FlushUpdate() ([]byte, error) { return nil, nil }
func (e *aliasedEntity) StateRevision() uint64        { return 1 }
func (e *aliasedEntity) FullUpdate() ([]byte, error)  { return []byte{e.scores["a"]}, nil }

// Entities that do not opt in are encoded at every capture, even with a
// StateRevision, so state changed behind their revision is still captured.
func TestRecordCacheSkipsEntitiesWithoutOptIn(t *testing.T) {
	scores := map[string]byte{"a": 1}
	entities := []registry.IncarnatedEntity{inc(&aliasedEntity{id: 1, scores: scores}, 0, 1)}
	c := &RecordCache{}
	if _, err := c.Capture(entities, "fp"); err != nil {
		t.Fatal(err)
	}
	scores["a"] = 9
	data, err := c.Capture(entities, "fp")
	if err != nil {
		t.Fatal(err)
	}
	records, _ := Decode(data, "fp")
	if len(records) != 1 || records[0].StateData[0] != 9 {
		t.Fatalf("cached capture %+v, want the changed state 9", records)
	}
	if len(c.entries) != 0 {
		t.Fatalf("cache holds %d entries for an entity that did not opt in", len(c.entries))
	}
}

// The cached state is a copy: an entity reusing the buffer FullUpdate
// returned does not change later captures.
func TestRecordCacheCopiesState(t *testing.T) {
	e := &revisionedEntity{id: 1, state: []byte("abc")}
	entities := []registry.IncarnatedEntity{inc(e, 0, 1)}
	c := &RecordCache{}
	first, err := c.Capture(entities, "fp")
	if err != nil {
		t.Fatal(err)
	}
	copy(e.buf, "zzzz")
	second, err := c.Capture(entities, "fp")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := Decode(first, "fp")
	b, _ := Decode(second, "fp")
	if len(a) != 1 || len(b) != 1 || !bytes.Equal(a[0].StateData, b[0].StateData) {
		t.Fatalf("records changed with the entity's buffer: %v then %v", a, b)
	}
}

// capturedState captures entities through c and returns the state of entity id.
func capturedState(t *testing.T, c *RecordCache, entities []registry.IncarnatedEntity, id int64) []byte {
	t.Helper()
	data, err := c.Capture(entities, "fp")
	if err != nil {
		t.Fatal(err)
	}
	records, err := Decode(data, "fp")
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range records {
		if rec.EntityID == id {
			return rec.StateData
		}
	}
	t.Fatalf("no record for entity %d", id)
	return nil
}

// The same pointer registered again in a new incarnation is encoded again,
// even when it was given new state at the revision it had before.
func TestRecordCacheNewIncarnationEncodesAgain(t *testing.T) {
	e := &revisionedEntity{id: 1, revision: 4, state: []byte("old")}
	c := &RecordCache{}
	capturedState(t, c, []registry.IncarnatedEntity{inc(e, 0, 1)}, 1)
	// Deleted, hydrated with other state at the same revision, registered
	// again under the same ID.
	e.state = []byte("new")
	if got := capturedState(t, c, []registry.IncarnatedEntity{inc(e, 0, 2)}, 1); !bytes.Equal(got[1:], []byte("new")) {
		t.Fatalf("new incarnation captured %q, want the new state", got[1:])
	}
}

// Without an incarnation an entity is encoded at every capture.
func TestRecordCacheNeedsIncarnation(t *testing.T) {
	e := &revisionedEntity{id: 1, state: []byte("a")}
	entities := []registry.IncarnatedEntity{inc(e, 0, 0)}
	c := &RecordCache{}
	capturedState(t, c, entities, 1)
	capturedState(t, c, entities, 1)
	if e.calls.Load() != 2 || len(c.entries) != 0 {
		t.Fatalf("encoded %d times with %d entries, want 2 and 0", e.calls.Load(), len(c.entries))
	}
}

// A capture whose input repeats an ID still drops entities it did not see.
func TestRecordCacheRepeatedIDDropsUnseen(t *testing.T) {
	one := &revisionedEntity{id: 1, state: []byte("a")}
	two := &revisionedEntity{id: 2, state: []byte("b")}
	c := &RecordCache{}
	capturedState(t, c, []registry.IncarnatedEntity{inc(one, 0, 1), inc(two, 0, 2)}, 1)
	capturedState(t, c, []registry.IncarnatedEntity{inc(one, 0, 1), inc(one, 0, 1)}, 1)
	if _, kept := c.entries[2]; kept || len(c.entries) != 1 {
		t.Fatalf("cache holds %d entries (entity 2 kept: %t), want only entity 1", len(c.entries), kept)
	}
}

// A capture that encodes one incarnation of an ID and reuses another still
// drops entities it did not see.
func TestRecordCacheMixedHitAndMissDropsUnseen(t *testing.T) {
	one := &revisionedEntity{id: 1, state: []byte("a")}
	two := &revisionedEntity{id: 2, state: []byte("b")}
	c := &RecordCache{}
	capturedState(t, c, []registry.IncarnatedEntity{inc(one, 0, 1), inc(two, 0, 2)}, 1)
	capturedState(t, c, []registry.IncarnatedEntity{inc(one, 0, 3), inc(one, 0, 1)}, 1)
	if _, kept := c.entries[2]; kept || len(c.entries) != 1 {
		t.Fatalf("cache holds %d entries (entity 2 kept: %t), want only entity 1", len(c.entries), kept)
	}
}

func inc(e registry.Entity, space registry.SpaceID, incarnation uint64) registry.IncarnatedEntity {
	return registry.IncarnatedEntity{SpacedEntity: registry.SpacedEntity{Entity: e, Space: space}, Incarnation: incarnation}
}

func spaced(entities []registry.IncarnatedEntity) []registry.SpacedEntity {
	out := make([]registry.SpacedEntity, len(entities))
	for i, e := range entities {
		out[i] = e.SpacedEntity
	}
	return out
}

// epochEntity changes its state without a new revision, advancing its
// record epoch instead.
type epochEntity struct {
	revisionedEntity
	epoch uint64
}

func (e *epochEntity) SnapshotRecordEpoch() uint64 { return e.epoch }

// A RecordEpocher whose epoch advanced is encoded again at the same revision.
func TestRecordCacheHonorsRecordEpoch(t *testing.T) {
	e := &epochEntity{revisionedEntity: revisionedEntity{id: 1, revision: 4, state: []byte("old")}}
	c := &RecordCache{}
	entities := []registry.IncarnatedEntity{inc(e, 0, 1)}
	capturedState(t, c, entities, 1)
	capturedState(t, c, entities, 1)
	if e.calls.Load() != 1 {
		t.Fatalf("unchanged entity encoded %d times, want 1", e.calls.Load())
	}
	e.state, e.epoch = []byte("new"), 1
	if got := capturedState(t, c, entities, 1); !bytes.Equal(got[1:], []byte("new")) {
		t.Fatalf("captured %q after the epoch advanced, want the new state", got[1:])
	}
}

// applyRaceEntity is a reusable entity with a record epoch whose StateRevision
// can run a hook once, to place an ApplyState between the capture's reads.
type applyRaceEntity struct {
	id            int64
	revision      uint64
	epoch         uint64
	state         string
	afterRevision func()
}

func (e *applyRaceEntity) EntityID() int64              { return e.id }
func (e *applyRaceEntity) TypeName() string             { return "Epoch" }
func (e *applyRaceEntity) Position() (float32, float32) { return 0, 0 }
func (e *applyRaceEntity) IsGlobal() bool               { return false }
func (e *applyRaceEntity) FlushUpdate() ([]byte, error) { return nil, nil }
func (e *applyRaceEntity) ReusableSnapshotRecord() bool { return true }
func (e *applyRaceEntity) SnapshotRecordEpoch() uint64  { return e.epoch }
func (e *applyRaceEntity) FullUpdate() ([]byte, error)  { return []byte(e.state), nil }
func (e *applyRaceEntity) StateRevision() uint64 {
	r := e.revision
	if hook := e.afterRevision; hook != nil {
		e.afterRevision = nil
		hook()
	}
	return r
}

// An ApplyState between the capture's revision read and its encoding must
// not leave the applied state cached under the revision read before it:
// once a setter brings the entity back to that revision, the next capture
// would reuse the applied, outdated state.
func TestRecordCacheApplyStateDuringCapture(t *testing.T) {
	e := &applyRaceEntity{id: 1, revision: 2, state: "rev2"}
	e.afterRevision = func() { e.revision, e.state, e.epoch = 1, "applied", e.epoch+1 } // ApplyState
	c := &RecordCache{}
	entities := []registry.IncarnatedEntity{inc(e, 0, 1)}
	capturedState(t, c, entities, 1)
	e.revision, e.state = 2, "set after apply" // one setter
	if got := capturedState(t, c, entities, 1); string(got) != "set after apply" {
		t.Fatalf("captured %q, want the state after the setter", got)
	}
}
