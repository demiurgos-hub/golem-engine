package registry

import (
	"slices"
	"testing"
)

// plainTestEntity has no Tick method.
type plainTestEntity struct{ id int64 }

func (e *plainTestEntity) EntityID() int64              { return e.id }
func (e *plainTestEntity) TypeName() string             { return "plain" }
func (e *plainTestEntity) Position() (float32, float32) { return 0, 0 }
func (e *plainTestEntity) IsGlobal() bool               { return false }
func (e *plainTestEntity) FlushUpdate() ([]byte, error) { return nil, nil }
func (e *plainTestEntity) FullUpdate() ([]byte, error)  { return nil, nil }

// TestTickAllFollowsEveryPublicationPath checks that TickAll reaches exactly
// the published entities with Tick, however they were added or removed.
func TestTickAllFollowsEveryPublicationPath(t *testing.T) {
	r := NewRegistry()
	var ticked []int64
	ticker := func(id int64) *lifecycleTestEntity {
		return &lifecycleTestEntity{id: id, tick: func() { ticked = append(ticked, id) }}
	}
	tickOnce := func() []int64 {
		ticked = ticked[:0]
		r.TickAll(1)
		slices.Sort(ticked)
		return slices.Clone(ticked)
	}
	want := func(step string, ids ...int64) {
		t.Helper()
		if got := tickOnce(); !slices.Equal(got, ids) {
			t.Fatalf("%s: ticked %v, want %v", step, got, ids)
		}
	}

	want("empty")
	for _, add := range []func() error{
		func() error { return r.Add(ticker(1)) },
		func() error { return r.AddWithoutSpawn(ticker(2)) },
		func() error { return r.AddOwned(ticker(3), 9) },
		func() error { return r.Add(&plainTestEntity{id: 4}) },
		func() error { return r.AddProvisional(ticker(5), 9) },
	} {
		if err := add(); err != nil {
			t.Fatal(err)
		}
	}
	want("added", 1, 2, 3)
	if err := r.CommitProvisional(5); err != nil {
		t.Fatal(err)
	}
	want("committed", 1, 2, 3, 5)
	if err := r.AddProvisional(ticker(6), 9); err != nil {
		t.Fatal(err)
	}
	r.DiscardProvisional(6)
	r.DeleteEntity(2)
	r.DeleteEntity(4)
	want("deleted", 1, 3, 5)

	if err := r.ReplaceWithoutHooks([]RestoreEntry{
		{Entity: ticker(7)},
		{Entity: &plainTestEntity{id: 8}},
		{Entity: ticker(9)},
	}); err != nil {
		t.Fatal(err)
	}
	want("replaced", 7, 9)
	if err := r.Add(ticker(10)); err != nil {
		t.Fatal(err)
	}
	r.DeleteEntity(7)
	want("after replace", 9, 10)
	if err := r.ReplaceWithoutHooks([]RestoreEntry{{Entity: ticker(11)}, {Entity: ticker(11)}}); err == nil {
		t.Fatal("duplicate restore accepted")
	}
	want("failed replace keeps the tickers", 9, 10)
	if err := r.ReplaceWithoutHooks(nil); err != nil {
		t.Fatal(err)
	}
	want("emptied")
}

// TestTickAllLetsTickersChangeTheRegistry checks that a Tick may add and
// delete entities: the ticks of one TickAll go to exactly the tickers
// published when it started.
func TestTickAllLetsTickersChangeTheRegistry(t *testing.T) {
	r := NewRegistry()
	var ticked []int64
	late := &lifecycleTestEntity{id: 3, tick: func() { ticked = append(ticked, 3) }}
	spawner := &lifecycleTestEntity{id: 1}
	spawner.tick = func() {
		ticked = append(ticked, 1)
		if _, ok := r.Get(3); !ok {
			if err := r.Add(late); err != nil {
				t.Error(err)
			}
		}
		r.DeleteEntity(2)
	}
	victim := &lifecycleTestEntity{id: 2, tick: func() { ticked = append(ticked, 2) }}
	for _, e := range []Entity{spawner, victim} {
		if err := r.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	r.TickAll(1)
	// The captured set ticks whole: 2 ticks even when 1 deleted it first,
	// and 3, added during the pass, waits for the next one.
	slices.Sort(ticked)
	if !slices.Equal(ticked, []int64{1, 2}) {
		t.Fatalf("first tick = %v, want [1 2]", ticked)
	}
	ticked = ticked[:0]
	r.TickAll(1)
	slices.Sort(ticked)
	if !slices.Equal(ticked, []int64{1, 3}) {
		t.Fatalf("second tick = %v, want [1 3]", ticked)
	}
}

func TestAppendAllReusesTheBufferAndSkipsProvisional(t *testing.T) {
	r := NewRegistry()
	for id := int64(1); id <= 3; id++ {
		if err := r.Add(&plainTestEntity{id: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.AddProvisional(&plainTestEntity{id: 4}, 9); err != nil {
		t.Fatal(err)
	}
	buf := make([]Entity, 1, 8)
	buf[0] = &plainTestEntity{id: 99}
	got := r.AppendAll(buf)
	if len(got) != 4 || got[0].EntityID() != 99 || &got[0] != &buf[0] {
		t.Fatalf("AppendAll did not append in place: %d entities", len(got))
	}
	ids := []int64{}
	for _, e := range got[1:] {
		ids = append(ids, e.EntityID())
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []int64{1, 2, 3}) {
		t.Fatalf("AppendAll ids = %v", ids)
	}
}
