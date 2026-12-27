package interest

import (
	"math/rand"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func TestPresenceCoversEveryKnownEntity(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	reg := registry.NewRegistry()
	m := NewManager(8)
	m.TrackPresence()
	live := map[int64]bool{}
	var arena DiffArena
	for sid := int64(1); sid <= 12; sid++ {
		m.AssignFOI(sid, sid, 20, 4)
	}
	for tick := range 400 {
		for range 6 {
			id := int64(1 + rng.Intn(120))
			if live[id] {
				reg.DeleteEntity(id)
				delete(live, id)
			} else if err := reg.Add(&testEntity{id: id, x: rng.Float64() * 80, y: rng.Float64() * 80}); err != nil {
				t.Fatal(err)
			} else {
				live[id] = true
			}
		}
		m.UpdateGrid(reg)
		for id := int64(1); id <= 120; id++ {
			if len(m.AppendSessionsKnowing(nil, id)) > 0 && !m.MayKnow(id) {
				t.Fatalf("tick %d denies a known entity before the diff", tick)
			}
		}
		m.ComputeDiffsInto(&arena, nil)
		for id := int64(1); id <= 120; id++ {
			if (live[id] || len(m.AppendSessionsKnowing(nil, id)) > 0) && !m.MayKnow(id) {
				t.Fatalf("tick %d denies entity %d", tick, id)
			}
		}
	}
	for id := range live {
		reg.DeleteEntity(id)
	}
	m.UpdateGrid(reg)
	m.ComputeDiffsInto(&arena, nil)
	for i := range m.presence.counts {
		if n := m.presence.counts[i].Load(); n != 0 {
			t.Fatalf("bucket %d leaked %d", i, n)
		}
	}
}
