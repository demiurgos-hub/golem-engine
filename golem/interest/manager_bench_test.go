package interest

import (
	"fmt"
	"sync"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func BenchmarkManagerComputeDiffs(b *testing.B) {
	b.Run("stable_200sessions_1000nearby", func(b *testing.B) {
		reg := registry.NewRegistry()
		mgr := NewManager(4)

		const sessionCount = 200
		const nearbyCount = 1000

		for i := 0; i < sessionCount; i++ {
			id := int64(i + 1)
			e := &testEntity{
				id:   id,
				x:    float64(i % 10),
				y:    float64(i / 10),
				full: []byte(fmt.Sprintf("player-%d", id)),
			}
			if err := reg.Add(e); err != nil {
				b.Fatalf("Add anchor %d: %v", id, err)
			}
			mgr.AssignFOI(id, id, 12, 2)
		}

		for i := 0; i < nearbyCount; i++ {
			id := int64(sessionCount + i + 1)
			e := &testEntity{
				id:   id,
				x:    float64(i % 20),
				y:    float64(i / 20),
				full: []byte(fmt.Sprintf("mob-%d", id)),
			}
			if err := reg.Add(e); err != nil {
				b.Fatalf("Add mob %d: %v", id, err)
			}
		}

		mgr.UpdateGrid(reg)
		mgr.ComputeDiffs()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			mgr.UpdateGrid(reg)
			mgr.ComputeDiffs()
		}
	})

	b.Run("stable_50sessions_200nearby", func(b *testing.B) {
		reg := registry.NewRegistry()
		mgr := NewManager(4)

		const sessionCount = 50
		const nearbyCount = 200

		for i := 0; i < sessionCount; i++ {
			id := int64(i + 1)
			e := &testEntity{
				id:   id,
				x:    float64(i % 10),
				y:    float64(i / 10),
				full: []byte(fmt.Sprintf("player-%d", id)),
			}
			if err := reg.Add(e); err != nil {
				b.Fatalf("Add anchor %d: %v", id, err)
			}
			mgr.AssignFOI(id, id, 10, 2)
		}

		for i := 0; i < nearbyCount; i++ {
			id := int64(sessionCount + i + 1)
			e := &testEntity{
				id:   id,
				x:    float64(i % 20),
				y:    float64(i / 20),
				full: []byte(fmt.Sprintf("mob-%d", id)),
			}
			if err := reg.Add(e); err != nil {
				b.Fatalf("Add mob %d: %v", id, err)
			}
		}

		mgr.UpdateGrid(reg)
		mgr.ComputeDiffs()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			mgr.UpdateGrid(reg)
			mgr.ComputeDiffs()
		}
	})

	b.Run("churn_50sessions_unique_candidates", func(b *testing.B) {
		reg := registry.NewRegistry()
		mgr := NewManager(4)

		const sessionCount = 50

		for i := 0; i < sessionCount; i++ {
			id := int64(i + 1)
			e := &testEntity{
				id:   id,
				x:    float64(i % 10),
				y:    float64(i / 10),
				full: []byte(fmt.Sprintf("player-%d", id)),
			}
			if err := reg.Add(e); err != nil {
				b.Fatalf("Add anchor %d: %v", id, err)
			}
			mgr.AssignFOI(id, id, 10, 2)
		}

		nextID := int64(10_000)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			movers := make([]int64, 0, sessionCount)
			for j := 0; j < sessionCount; j++ {
				id := nextID
				nextID++
				movers = append(movers, id)
				e := &testEntity{
					id:   id,
					x:    float64(j % 10),
					y:    float64(j / 10),
					full: []byte(fmt.Sprintf("spawn-%d", id)),
				}
				if err := reg.Add(e); err != nil {
					b.Fatalf("Add churn entity %d: %v", id, err)
				}
			}

			mgr.UpdateGrid(reg)
			mgr.ComputeDiffs()

			for _, id := range movers {
				reg.DeleteEntity(id)
			}
			mgr.UpdateGrid(reg)
			mgr.ComputeDiffs()
		}
	})
}

// lockedBenchEntity reads its position under a mutex, as generated entities do.
type lockedBenchEntity struct {
	mu   sync.Mutex
	id   int64
	x, y float32
}

func (e *lockedBenchEntity) EntityID() int64  { return e.id }
func (e *lockedBenchEntity) TypeName() string { return "bench" }
func (e *lockedBenchEntity) IsGlobal() bool   { return false }
func (e *lockedBenchEntity) Position() (float32, float32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.x, e.y
}
func (e *lockedBenchEntity) setPosition(x, y float32) {
	e.mu.Lock()
	e.x, e.y = x, y
	e.mu.Unlock()
}
func (e *lockedBenchEntity) FlushUpdate() ([]byte, error) { return nil, nil }
func (e *lockedBenchEntity) FullUpdate() ([]byte, error)  { return nil, nil }

// BenchmarkUpdateGrid measures UpdateGrid alone over 16,384 entities, one per
// 32 m cell, of which movers change position every call (within their cell on
// most calls). spaces=1 runs the single-space loop, spaces=4 deals the
// entities round-robin over spaces 0-3 and stray puts one entity outside
// space 0. churn deletes one entity and adds another every call.
func BenchmarkUpdateGrid(b *testing.B) {
	for _, tc := range []struct {
		name   string
		spaces int
		stray  bool
		movers int
		churn  bool
	}{
		{"spaces=1/static", 1, false, 0, false},
		{"spaces=1/movers=64", 1, false, 64, false},
		{"spaces=1+stray/static", 1, true, 0, false},
		{"spaces=1+stray/movers=64", 1, true, 64, false},
		{"spaces=4/static", 4, false, 0, false},
		{"spaces=4/movers=64", 4, false, 64, false},
		{"spaces=4/movers=64/churn", 4, false, 64, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			const side = 128
			reg := registry.NewRegistry()
			mgr := NewManager(32)
			ents := make([]*lockedBenchEntity, side*side)
			for i := range ents {
				e := &lockedBenchEntity{id: int64(i + 1), x: float32(i%side)*32 + 16, y: float32(i/side)*32 + 16}
				ents[i] = e
				if err := reg.Add(e); err != nil {
					b.Fatal(err)
				}
				space := registry.SpaceID(i % tc.spaces)
				if tc.stray && i == 0 {
					space = 9
				}
				if space != 0 {
					reg.SetSpace(e.id, space)
				}
			}
			nextID := int64(len(ents) + 1)
			churned := ents[len(ents)-1]
			step := func(i int) {
				for j := 0; j < tc.movers; j++ {
					e := ents[j*97]
					// 0.25 m per call across a 32 m cell.
					e.setPosition(float32((j*97)%side)*32+float32(i%256)*0.25, e.y)
				}
				if tc.churn {
					space, _ := reg.Space(churned.id)
					reg.DeleteEntity(churned.id)
					churned = &lockedBenchEntity{id: nextID, x: churned.x, y: churned.y}
					nextID++
					if err := reg.Add(churned); err != nil {
						b.Fatal(err)
					}
					reg.SetSpace(churned.id, space)
				}
				mgr.UpdateGrid(reg)
			}
			for i := 0; i < 3; i++ {
				step(i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				step(i)
			}
		})
	}
}
