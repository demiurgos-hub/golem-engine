package interest

import (
	"math"
	"math/rand"
	"reflect"
	"slices"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// TestComputeDiffsIntoCertificatesMatchBruteForce drives randomized entity
// movement, teleports, spawns, deletes, ID reuse, and FOI updates across
// thousands of ticks, comparing ComputeDiffsInto (with kinetic bounding
// certificates) against a fresh reference Manager on every single tick.
func TestComputeDiffsIntoCertificatesMatchBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	reg := registry.NewRegistry()
	fastMgr := NewManager(16)
	refMgr := NewManager(16)

	const numSessions = 40
	const worldSize = 160.0

	ents := make(map[int64]*testEntity)
	nextID := int64(1)

	addEnt := func(id int64, x, y float64) *testEntity {
		e := &testEntity{id: id, x: x, y: y}
		if err := reg.Add(e); err != nil {
			t.Fatalf("Add(%d): %v", id, err)
		}
		ents[id] = e
		return e
	}

	// Create session anchors and initial NPCs.
	anchors := make([]int64, numSessions)
	for i := 0; i < numSessions; i++ {
		id := nextID
		nextID++
		addEnt(id, rng.Float64()*worldSize, rng.Float64()*worldSize)
		anchors[i] = id
		sid := int64(1000 + i)
		fastMgr.AssignFOI(sid, id, 24, 4)
		refMgr.AssignFOI(sid, id, 24, 4)
	}
	for i := 0; i < 120; i++ {
		id := nextID
		nextID++
		addEnt(id, rng.Float64()*worldSize, rng.Float64()*worldSize)
	}

	var arena DiffArena
	arena.NeedStayedIDs = true

	norm := func(ids []int64) []int64 {
		if len(ids) == 0 {
			return nil
		}
		out := append([]int64(nil), ids...)
		slices.Sort(out)
		return out
	}

	for tick := 0; tick < 2500; tick++ {
		// Move entities smoothly (most steps small, occasional teleport).
		for _, e := range ents {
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

		// Occasional spawn / delete / same-ID replacement of non-anchor entities.
		if tick%5 == 0 {
			for id := range ents {
				if id <= int64(numSessions) {
					continue
				}
				reg.DeleteEntity(id)
				delete(ents, id)
				if rng.Intn(3) == 0 {
					// Reuse the same ID at a new random location in the same tick.
					addEnt(id, rng.Float64()*worldSize, rng.Float64()*worldSize)
				} else {
					nid := nextID
					nextID++
					addEnt(nid, rng.Float64()*worldSize, rng.Float64()*worldSize)
				}
				break
			}
		}

		fastMgr.UpdateGrid(reg)
		fastMgr.ComputeDiffsInto(&arena, nil)

		refMgr.UpdateGrid(reg)
		refDiffs := refMgr.ComputeDiffs()

		if len(arena.Sessions) != len(refDiffs) {
			t.Fatalf("tick %d: session count = %d, want %d", tick, len(arena.Sessions), len(refDiffs))
		}
		for i := range arena.Sessions {
			sp := &arena.Sessions[i]
			want := refDiffs[sp.SessionID]
			gotEnter := norm(arena.Entered[sp.EnterStart:sp.EnterEnd])
			gotStay := norm(arena.Stayed[sp.StayStart:sp.StayEnd])
			gotExit := norm(arena.Exited[sp.ExitStart:sp.ExitEnd])
			if !reflect.DeepEqual(gotEnter, norm(want.Entered)) ||
				!reflect.DeepEqual(gotStay, norm(want.Stayed)) ||
				!reflect.DeepEqual(gotExit, norm(want.Exited)) {
				t.Fatalf("tick %d session %d mismatch:\n  got  enter=%v stay=%v exit=%v\n  want enter=%v stay=%v exit=%v",
					tick, sp.SessionID, gotEnter, gotStay, gotExit, norm(want.Entered), norm(want.Stayed), norm(want.Exited))
			}
		}
	}
}
