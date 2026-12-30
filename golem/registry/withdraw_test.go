package registry

import "testing"

func TestWithdrawRetiresPendingEntityReferences(t *testing.T) {
	r := NewRegistry()
	// Two lifetimes before a flush, with an unrelated publication in between.
	old := &lifecycleTestEntity{id: 7}
	current := &lifecycleTestEntity{id: 7}
	other := &lifecycleTestEntity{id: 8}
	if err := r.Add(old); err != nil {
		t.Fatal(err)
	}
	r.DeleteEntity(7)
	if err := r.Add(other); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(current); err != nil {
		t.Fatal(err)
	}
	since := r.StructVersion()
	r.Withdraw(7, true)
	if len(r.spawned) != 1 || r.spawned[0] != other {
		t.Errorf("pending spawns retain a withdrawn identity: %v", r.spawned)
	}
	for _, e := range r.spawned[:cap(r.spawned)] {
		if e == current {
			t.Error("spawn backing storage retains transferred entity")
		}
	}
	for _, event := range r.structLog {
		if event.Entity == current {
			t.Error("grid may read a transferred entity after withdrawal")
		}
	}
	if events, _, ok := r.ReadStructEvents(since, nil); !ok || len(events) != 1 || events[0].Kind != StructRemoved || events[0].ID != 7 {
		t.Fatalf("recent reader lost incremental removal: %v %v", events, ok)
	}
	if events, _, ok := r.ReadStructEvents(0, nil); ok {
		t.Fatalf("old reader must reconcile from the live registry: %v", events)
	}
	result, err := r.FlushAll()
	if err != nil || len(result.SpawnIDs) != 1 || result.SpawnIDs[0] != 8 || len(result.Removals) != 2 {
		t.Fatalf("unrelated lifecycle lost: %+v %v", result, err)
	}
}
