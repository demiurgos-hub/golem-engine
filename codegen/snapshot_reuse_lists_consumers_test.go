package codegen

// goSnapshotReuseListsContract checks every public boundary of an opted-in
// snapshot_reuse type with list, dict and custom vars (Terrain): nothing a
// caller holds aliases stored state, so writes through it change neither
// FullUpdate nor a reused snapshot record. It also benchmarks captures of
// the game's terrain shape (Chunk, ChunkPlain); run them with
// GOLEM_CONSUMER_BENCH=1.
const goSnapshotReuseListsContract = `package generated

import (
	"bytes"
	"fmt"
	"math"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func terrainInputs() ([]byte, []Item, []int32, map[string]Recipe, Recipe, [][]byte, []Stack) {
	recipe := func(n uint32) Recipe {
		return Recipe{Id: 1, Inputs: []Stack{{ItemId: 1, Count: n}}, Output: Stack{ItemId: 2}, Tags: []string{"t"}, Weights: []float32{1}}
	}
	return []byte{1, 2}, []Item{{Id: 1}, {Id: 2}}, []int32{3, 4}, map[string]Recipe{"a": recipe(5)}, recipe(6), [][]byte{{7}}, []Stack{{ItemId: 8}}
}

func TestSnapshotReuseListsShareNothing(t *testing.T) {
	blob, harvest, counts, named, plan, chunks, seed := terrainInputs()
	e := NewSyncedTerrain(0, 0, blob, harvest, counts, named, plan, chunks, seed, 40)
	srv := golem.NewServer(golem.ServerConfig{ReuseSnapshotRecords: true})
	if err := srv.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	want, _ := e.FullUpdate()
	check := func(step string) {
		t.Helper()
		if got, _ := e.FullUpdate(); !bytes.Equal(got, want) {
			t.Fatalf("%s changed the entity's state", step)
		}
		data, err := srv.CaptureSnapshot("fp")
		if err != nil {
			t.Fatal(err)
		}
		records, err := snapshot.Decode(data, "fp")
		if err != nil || len(records) != 1 || !bytes.Equal(records[0].StateData, want) {
			t.Fatalf("%s: captured state differs from FullUpdate", step)
		}
	}
	check("prime")

	// Constructor arguments.
	blob[0], harvest[0].Id, counts[0], chunks[0][0], seed[0].ItemId = 9, 9, 9, 9, 9
	named["a"].Inputs[0].Count, plan.Inputs[0].Count = 9, 9
	check("writing into constructor arguments")

	// Getters and read-only accessors.
	e.Harvest()[0].Id = 9
	e.Counts()[0] = 9
	e.Named()["a"].Inputs[0].Count = 9
	e.Plan().Inputs[0].Count = 9
	e.Chunks()[0][0] = 9
	e.Seed()[0].ItemId = 9
	e.ChunksAt(0)[0] = 9
	if r, ok := e.NamedGet("a"); ok {
		r.Inputs[0].Count = 9
	}
	if e.HarvestLen() != 2 || e.HarvestAt(1).Id != 2 || e.CountsAt(1) != 4 || e.NamedLen() != 1 || e.ChunksLen() != 1 {
		t.Fatal("read-only accessors")
	}
	// sync: once collections have the accessors too.
	if e.SeedLen() != 1 || e.SeedAt(0).ItemId != 8 {
		t.Fatal("read-only accessors of a sync: once list")
	}
	if _, ok := e.NamedGet("missing"); ok {
		t.Fatal("NamedGet found a missing key")
	}
	check("writing into getter results")

	// Setters.
	newHarvest, newNamed, newPlan, newChunks := []Item{{Id: 3}}, map[string]Recipe{"b": {Inputs: []Stack{{Count: 1}}}}, Recipe{Inputs: []Stack{{Count: 2}}}, [][]byte{{4}}
	e.SetHarvest(newHarvest)
	e.SetNamed(newNamed)
	e.SetPlan(newPlan)
	e.SetChunks(newChunks)
	want, _ = e.FullUpdate()
	check("setters")
	newHarvest[0].Id, newChunks[0][0] = 9, 9
	newNamed["b"].Inputs[0].Count, newPlan.Inputs[0].Count = 9, 9
	check("writing into setter arguments")

	// FlushDelta, FullState and ApplyState.
	d := e.FlushDelta()
	if d == nil || len(d.Harvest) != 1 || d.Plan == nil {
		t.Fatalf("delta %+v", d)
	}
	d.Harvest[0].Id, d.Chunks[0][0] = 9, 9
	d.Named["b"].Inputs[0].Count, d.Plan.Inputs[0].Count = 9, 9
	check("writing into a FlushDelta result")
	st := e.FullState()
	st.Harvest[0].Id, st.Counts[0], st.Chunks[0][0], st.Seed[0].ItemId = 9, 9, 9, 9
	st.Named["b"].Inputs[0].Count, st.Plan.Inputs[0].Count = 9, 9
	check("writing into a FullState result")
	st = e.FullState()
	e.ApplyState(st)
	st.Harvest[0].Id, st.Counts[0], st.Chunks[0][0], st.Seed[0].ItemId = 9, 9, 9, 9
	st.Named["b"].Inputs[0].Count, st.Plan.Inputs[0].Count = 9, 9
	check("writing into the state given to ApplyState")
}

// A float list element going from +0 to -0 is a change: it reaches the wire.
// The same NaN again is not.
func TestCustomVarFloatListElementsCompareBits(t *testing.T) {
	e := &SyncedTerrain{entityID: 42}
	e.SetPlan(Recipe{Weights: []float32{0}})
	rev := e.StateRevision()
	before, _ := e.FullUpdate()
	e.SetPlan(Recipe{Weights: []float32{float32(math.Copysign(0, -1))}})
	if e.StateRevision() == rev {
		t.Fatal("setting -0 over +0 left the revision unchanged")
	}
	if after, _ := e.FullUpdate(); bytes.Equal(after, before) {
		t.Fatal("the full update does not carry -0")
	}
	if w := e.Plan().Weights[0]; !math.Signbit(float64(w)) {
		t.Fatalf("stored weight %v lost its sign", w)
	}
	nan := float32(math.NaN())
	e.SetPlan(Recipe{Weights: []float32{nan}})
	rev = e.StateRevision()
	e.SetPlan(Recipe{Weights: []float32{nan}})
	if e.StateRevision() != rev {
		t.Fatal("setting the same NaN again changed the revision")
	}
}

// An empty list in a shared delta still clears the list on the wire.
func TestSnapshotReuseListsDeltaClears(t *testing.T) {
	e := &SyncedTerrain{entityID: 41}
	e.SetHarvest(nil)
	raw, _ := e.FlushUpdate()
	var u EntityUpdate
	if err := u.Unmarshal(raw); err != nil {
		t.Fatal(err)
	}
	d := u.Payload.(*EntityUpdate_TerrainDelta).TerrainDelta
	if d.Harvest == nil || len(d.Harvest) != 0 {
		t.Fatalf("cleared list delta = %#v", d.Harvest)
	}
}

func chunkLayers() (l1, l2, l3, l4 []byte) {
	return bytes.Repeat([]byte{1}, 256), bytes.Repeat([]byte{2}, 256), bytes.Repeat([]byte{3}, 256), bytes.Repeat([]byte{4}, 256)
}

func chunkNodes(seed int) []Item {
	nodes := make([]Item, 6)
	for i := range nodes {
		nodes[i] = Item{Id: int32(seed + i), Value: float32(i)}
	}
	return nodes
}

// BenchmarkCapture captures a snapshot of 16,384 terrain chunks of the
// game's shape, with snapshot_reuse (none or four changed between captures)
// and without it.
func BenchmarkCapture(b *testing.B) {
	const n = 16384
	for _, tc := range []struct {
		name    string
		reuse   bool
		changed int
	}{
		{"reuse/changed=0", true, 0},
		{"reuse/changed=4", true, 4},
		{"plain/changed=0", false, 0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			srv := golem.NewServer(golem.ServerConfig{ReuseSnapshotRecords: true})
			l1, l2, l3, l4 := chunkLayers()
			var chunks []*SyncedChunk
			for i := 0; i < n; i++ {
				var err error
				if tc.reuse {
					c := NewSyncedChunk(float32(i), 0, l1, l2, l3, l4, chunkNodes(i), chunkNodes(i+1), chunkNodes(i+2), chunkNodes(i+3))
					chunks = append(chunks, c)
					err = srv.CreateEntity(c)
				} else {
					err = srv.CreateEntity(NewSyncedChunkPlain(float32(i), 0, l1, l2, l3, l4, chunkNodes(i), chunkNodes(i+1), chunkNodes(i+2), chunkNodes(i+3)))
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			if _, err := srv.CaptureSnapshot("fp"); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for j := 0; j < tc.changed; j++ {
					chunks[(i*7+j*977)%n].SetNodes1(chunkNodes(i + j))
				}
				if _, err := srv.CaptureSnapshot("fp"); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(n), "entities")
		})
	}
	_ = fmt.Sprint
}
`
