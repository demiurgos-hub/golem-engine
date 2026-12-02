package golem

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/pb"
)

// snapshotBenchEntity serializes like a generated entity: every FullUpdate
// allocates a fresh payload.
type snapshotBenchEntity struct {
	id      int64
	payload [96]byte
}

func (e *snapshotBenchEntity) EntityID() int64              { return e.id }
func (e *snapshotBenchEntity) TypeName() string             { return "SnapshotBench" }
func (e *snapshotBenchEntity) Position() (float32, float32) { return 0, 0 }
func (e *snapshotBenchEntity) IsGlobal() bool               { return false }
func (e *snapshotBenchEntity) FlushUpdate() ([]byte, error) { return nil, nil }
func (e *snapshotBenchEntity) FullUpdate() ([]byte, error) {
	return append([]byte(nil), e.payload[:]...), nil
}

// BenchmarkSaveSnapshotCallerTime measures how long SaveSnapshot blocks its
// caller, which is the tick when a game autosaves, and what it allocates
// there. The background file write is waited for outside the timer.
func BenchmarkSaveSnapshotCallerTime(b *testing.B) {
	for _, n := range []int{1000, 20000} {
		b.Run(fmt.Sprintf("entities=%d", n), func(b *testing.B) {
			s := NewServer(ServerConfig{})
			for i := 0; i < n; i++ {
				if err := s.CreateEntity(&snapshotBenchEntity{id: int64(i + 1)}); err != nil {
					b.Fatal(err)
				}
			}
			path := filepath.Join(b.TempDir(), "snap.bin")
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				done := s.SaveSnapshot("fp", path)
				b.StopTimer()
				if err := <-done; err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		})
	}
}

// generatedBenchState is the full state of generatedBenchEntity.
type generatedBenchState struct {
	EntityID         int64
	PosX, PosY, PosZ float32
	Revision         uint64
	Kind             string
	Health, Armor    uint32
	Owner            int64
	Flags            uint32
	Resources        []uint32
}

// generatedBenchEntity serializes like a generated entity: FullUpdate takes
// the entity's mutex, copies its fields into a state message and marshals it
// inside an EntityUpdate envelope, allocating on every call. StateRevision
// makes its records reusable.
type generatedBenchEntity struct {
	mu    sync.Mutex
	state generatedBenchState
}

func (e *generatedBenchEntity) EntityID() int64              { return e.state.EntityID }
func (e *generatedBenchEntity) SetEntityID(id int64)         { e.state.EntityID = id }
func (e *generatedBenchEntity) TypeName() string             { return "Terrain" }
func (e *generatedBenchEntity) Position() (float32, float32) { return e.state.PosX, e.state.PosY }
func (e *generatedBenchEntity) IsGlobal() bool               { return false }
func (e *generatedBenchEntity) FlushUpdate() ([]byte, error) { return nil, nil }
func (e *generatedBenchEntity) IsPersistent() bool           { return true }
func (e *generatedBenchEntity) ReusableSnapshotRecord() bool { return true }

func (e *generatedBenchEntity) StateRevision() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state.Revision
}

func (e *generatedBenchEntity) change() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state.Health++
	e.state.Revision++
}

func (e *generatedBenchEntity) FullUpdate() ([]byte, error) {
	e.mu.Lock()
	st := &generatedBenchState{}
	*st = e.state
	st.Resources = append([]uint32(nil), e.state.Resources...)
	e.mu.Unlock()
	w := &pb.Writer{}
	w.Tag(1, 0).Int64(st.EntityID)
	w.Tag(2, 5).Float32(st.PosX)
	w.Tag(3, 5).Float32(st.PosY)
	w.Tag(4, 5).Float32(st.PosZ)
	w.Tag(1000, 0).Uint64(st.Revision)
	w.Tag(5, 2).String(st.Kind)
	w.Tag(6, 0).Uint32(st.Health)
	w.Tag(7, 0).Uint32(st.Armor)
	w.Tag(8, 0).Int64(st.Owner)
	w.Tag(9, 0).Uint32(st.Flags)
	for _, r := range st.Resources {
		w.Tag(10, 0).Uint32(r)
	}
	env := &pb.Writer{}
	env.Tag(1, 2).Bytes(w.Finish())
	return env.Finish(), nil
}

// BenchmarkCaptureSnapshotMostlyUnchanged captures 16,384 persistent entities
// of which only a few change between captures, as in a world of static
// terrain, without and with ServerConfig.ReuseSnapshotRecords.
func BenchmarkCaptureSnapshotMostlyUnchanged(b *testing.B) {
	const n = 16384
	for _, changed := range []int{0, 160} {
		for _, reuse := range []bool{false, true} {
			b.Run(fmt.Sprintf("changed=%d/reuse=%t", changed, reuse), func(b *testing.B) {
				s := NewServer(ServerConfig{ReuseSnapshotRecords: reuse})
				entities := make([]*generatedBenchEntity, n)
				for i := range entities {
					entities[i] = &generatedBenchEntity{state: generatedBenchState{
						PosX: float32(i % 128), PosY: float32(i / 128), Kind: "rock",
						Health: 100, Armor: 5, Flags: uint32(i % 7), Resources: []uint32{3, 1, 4, 1},
					}}
					if err := s.CreateEntity(entities[i]); err != nil {
						b.Fatal(err)
					}
				}
				ctx := context.Background()
				if _, err := s.CaptureSnapshotOnTick(ctx, "fp"); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					for j := 0; j < changed; j++ {
						entities[(i*changed+j*97)%n].change()
					}
					if _, err := s.CaptureSnapshotOnTick(ctx, "fp"); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
