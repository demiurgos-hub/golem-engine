package interest

import (
	"math"
	"math/rand"
	"slices"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// Check the grid and certificate paths against an exhaustive distance test.
// The reference keeps its own visibility history for hysteresis and exits.
func TestComputeDiffsIntoCertificatesMatchBruteForce(t *testing.T) {
	t.Run("single", func(t *testing.T) { checkRandomInterest(t, false, 2500) })
	t.Run("spaces", func(t *testing.T) { checkRandomInterest(t, true, 400) })
}

func checkRandomInterest(t *testing.T, spaced bool, ticks int) {
	rng := rand.New(rand.NewSource(99))
	reg := registry.NewRegistry()
	m, filtered := NewManager(16), NewManager(16)
	const numSessions, worldSize = 40, 160.0
	var ents [numSessions + 120]*testEntity
	var spaces [len(ents)]registry.SpaceID
	var known [numSessions]map[int64]bool
	add := func(i int, id int64) {
		e := &testEntity{id: id, x: rng.Float64() * worldSize, y: rng.Float64() * worldSize}
		e.global = spaced && i%17 == 0 // Includes both global anchors and distant globals.
		addInSpace(t, reg, spaces[i], e)
		ents[i] = e
	}
	for i := range ents {
		if spaced {
			spaces[i] = registry.SpaceID(i % 3)
		}
		add(i, int64(i+1))
		if i < numSessions {
			m.AssignFOI(int64(1000+i), ents[i].id, 24, 4)
			filtered.AssignFOI(int64(1000+i), ents[i].id, 24, 4)
			known[i] = make(map[int64]bool)
		}
	}
	nextID := int64(len(ents) + 1)
	var arena DiffArena
	var borrowed, borrowedWithEnters bool
	for tick := 0; tick < ticks; tick++ {
		if spaced {
			// A deleted anchor keeps its last space until it returns in another.
			switch tick % 40 {
			case 5:
				reg.DeleteEntity(ents[1].id)
				ents[1] = nil
			case 11:
				spaces[1] = (spaces[1] + 1) % 3
				add(1, 2)
			}
			if i := rng.Intn(len(ents)); i != 1 {
				spaces[i] = (spaces[i] + 1) % 3
				if !reg.SetSpace(ents[i].id, spaces[i]) {
					t.Fatal("move failed")
				}
			}
		}
		// Move entities smoothly (most steps small, occasional teleport).
		for _, e := range ents {
			if e == nil {
				continue
			}
			switch rng.Intn(50) {
			case 0:
				// Teleport across the world.
				e.x = rng.Float64() * worldSize
				e.y = rng.Float64() * worldSize
			default:
				ang := rng.Float64() * 2 * math.Pi
				spd := rng.Float64() * 0.4
				e.x = math.Max(0, math.Min(worldSize, e.x+math.Cos(ang)*spd))
				e.y = math.Max(0, math.Min(worldSize, e.y+math.Sin(ang)*spd))
			}
		}

		if tick%5 == 0 {
			i := numSessions + rng.Intn(len(ents)-numSessions)
			id := ents[i].id
			reg.DeleteEntity(id)
			if rng.Intn(3) != 0 {
				id = nextID
				nextID++
			}
			add(i, id)
		}
		var allow func(int64, int64) bool
		if tick%13 == 0 {
			allow = func(sid, id int64) bool { return (sid+id)%7 != 0 }
		}
		arena.NeedStayedIDs = tick%2 == 0
		m.UpdateGrid(reg)
		m.ComputeDiffsInto(&arena, allow)
		filtered.UpdateGrid(reg)
		diffs := filtered.ComputeDiffsFiltered(allow)
		if len(arena.Sessions) != numSessions {
			t.Fatalf("tick %d: %d sessions", tick, len(arena.Sessions))
		}
		for i, sp := range arena.Sessions {
			sid := int64(1000 + i)
			if sp.SessionID != sid {
				t.Fatalf("session %d: got %d", sid, sp.SessionID)
			}
			diff := diffs[sid]
			if sp.Space != spaces[i] || diff == nil || diff.Space != spaces[i] {
				t.Fatalf("tick %d session %d: expected space %d, arena %d, diff %+v", tick, sid, spaces[i], sp.Space, diff)
			}
			anchored := ents[i] != nil && !ents[i].global
			var ax, ay float32
			if anchored {
				ax, ay = ents[i].Position()
			}
			prev := known[i]
			now := make(map[int64]bool, len(prev))
			var enter, stay, exit []int64
			for j, e := range ents {
				if e == nil || spaces[j] != spaces[i] {
					continue
				}
				if !anchored && !e.global {
					// Frozen locals remain known, without a stayed update.
					if prev[e.id] {
						now[e.id] = true
					}
					continue
				}
				if allow != nil && !allow(sid, e.id) {
					continue
				}
				x, y := e.Position()
				dx, dy := float64(x)-float64(ax), float64(y)-float64(ay)
				dist2 := dx*dx + dy*dy
				if prev[e.id] && (e.global || dist2 <= 28*28) {
					stay = append(stay, e.id)
				} else if e.global || dist2 <= 24*24 {
					enter = append(enter, e.id)
				} else {
					continue
				}
				now[e.id] = true
			}
			for id := range prev {
				if !now[id] {
					exit = append(exit, id)
				}
			}
			known[i] = now
			check := func(kind string, got, want []int64) {
				t.Helper()
				got = slices.Clone(got)
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Fatalf("tick %d session %d %s: got %v, want %v", tick, sid, kind, got, want)
				}
			}
			check("enter", arena.Entered[sp.EnterStart:sp.EnterEnd], enter)
			check("exit", arena.Exited[sp.ExitStart:sp.ExitEnd], exit)
			check("filtered enter", diff.Entered, enter)
			check("filtered stay", diff.Stayed, stay)
			check("filtered exit", diff.Exited, exit)
			if !anchored {
				for _, mgr := range []*Manager{m, filtered} {
					got := mgr.Known(sid)
					if len(got) != len(now) {
						t.Fatalf("tick %d session %d: frozen membership %v, want %v", tick, sid, got, now)
					}
					for id := range got {
						if !now[id] {
							t.Fatalf("tick %d session %d: unexpected frozen entity %d", tick, sid, id)
						}
					}
				}
			}
			if arena.NeedStayedIDs {
				check("stay", arena.Stayed[sp.StayStart:sp.StayEnd], stay)
			}
			slots := sp.StayedDirect
			if slots == nil {
				slots = arena.StayedSlots[sp.StayStart:sp.StayEnd]
			} else if len(slots) > 0 {
				borrowed = true
				borrowedWithEnters = borrowedWithEnters || len(enter) > 0
			}
			ids := make([]int64, len(slots))
			for j, slot := range slots {
				ids[j] = m.entSlots[slot].id
			}
			check("stayed slots", ids, stay)
		}
	}
	if !spaced && (!borrowed || !borrowedWithEnters) {
		t.Fatal("missing borrowed-slot coverage")
	}
}
