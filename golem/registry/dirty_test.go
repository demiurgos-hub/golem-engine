package registry

import (
	"encoding/binary"
	"errors"
	"math/rand"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
)

// reportEntity is a mutex-guarded entity with one replicated value. With
// accept it reports its changes through a DirtyHandle, as generated entities
// do; without, it declines the handle and is polled.
type reportEntity struct {
	mu         sync.Mutex
	id         int64
	accept     bool
	value      uint64
	dirty      uint64
	lastMask   uint64
	handle     *DirtyHandle
	flushCalls int
	flushErr   error
}

func (e *reportEntity) EntityID() int64              { return e.id }
func (e *reportEntity) TypeName() string             { return "report" }
func (e *reportEntity) Position() (float32, float32) { return 0, 0 }
func (e *reportEntity) IsGlobal() bool               { return false }

func (e *reportEntity) BindDirtyHandle(h *DirtyHandle) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.accept {
		return false
	}
	e.handle = h
	return true
}

func (e *reportEntity) Set(v uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.value == v {
		return
	}
	e.value = v
	if e.dirty == 0 && e.handle != nil {
		e.handle.Mark()
	}
	e.dirty |= 1
}

func (e *reportEntity) FlushUpdate() ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.flushCalls++
	if e.flushErr != nil {
		return nil, e.flushErr
	}
	mask := e.dirty
	e.lastMask = mask
	e.dirty = 0
	if mask == 0 {
		return nil, nil
	}
	return binary.LittleEndian.AppendUint64(nil, e.value), nil
}

func (e *reportEntity) FullUpdate() ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return binary.LittleEndian.AppendUint64([]byte{'F'}, e.value), nil
}

func (e *reportEntity) state() (dirty, lastMask uint64, flushCalls int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dirty, e.lastMask, e.flushCalls
}

// flushed is a FlushResult in a form that does not depend on map order.
type flushed struct {
	Spawns, Deltas map[int64]string
	Removals       []int64
}

func flushAll(t *testing.T, r *Registry) flushed {
	t.Helper()
	res, err := r.FlushAll()
	if err != nil {
		t.Fatal(err)
	}
	out := flushed{Spawns: map[int64]string{}, Deltas: map[int64]string{}}
	for i, id := range res.SpawnIDs {
		out.Spawns[id] = string(res.Spawns[i])
	}
	for i, id := range res.DeltaIDs {
		if _, dup := out.Deltas[id]; dup {
			t.Fatalf("entity %d flushed twice in one FlushAll", id)
		}
		out.Deltas[id] = string(res.Deltas[i])
	}
	out.Removals = append(out.Removals, res.Removals...)
	sort.Slice(out.Removals, func(i, j int) bool { return out.Removals[i] < out.Removals[j] })
	return out
}

// TestDirtyReportersFlushLikePolledEntities applies the same random adds,
// deletes, replacements under one ID, provisional commits, whole-registry
// replacements and value changes (before publication, in the spawn tick and
// later) to a registry of reporting entities and to one of polled entities.
// Every flush must return the same spawns, deltas and removals and leave every
// entity with the same dirty and last-flush masks.
func TestDirtyReportersFlushLikePolledEntities(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	regs := [2]*Registry{NewRegistry(), NewRegistry()}
	ents := [2]map[int64]*reportEntity{{}, {}}
	const ids = 48
	newPair := func(id int64, preDirty bool) [2]*reportEntity {
		var pair [2]*reportEntity
		v := rng.Uint64()
		for k := range pair {
			pair[k] = &reportEntity{id: id, accept: k == 0}
			if preDirty {
				pair[k].Set(v)
			}
		}
		return pair
	}
	for step := 0; step < 6000; step++ {
		for n := rng.Intn(5); n > 0; n-- {
			id := int64(1 + rng.Intn(ids))
			_, exists := ents[0][id]
			switch op := rng.Intn(10); {
			case !exists && op < 2:
				pair := newPair(id, rng.Intn(2) == 0)
				for k, r := range regs {
					if err := r.AddProvisional(pair[k]); err != nil {
						t.Fatal(err)
					}
					pair[k].Set(uint64(step)) // changed while provisional
					if err := r.CommitProvisional(id); err != nil {
						t.Fatal(err)
					}
					ents[k][id] = pair[k]
				}
			case !exists:
				pair := newPair(id, rng.Intn(2) == 0)
				for k, r := range regs {
					if err := r.Add(pair[k]); err != nil {
						t.Fatal(err)
					}
					ents[k][id] = pair[k]
				}
			case op == 0:
				for k, r := range regs {
					r.DeleteEntity(id)
					delete(ents[k], id)
				}
			case op == 1:
				// Same ID, new entity, within one tick.
				pair := newPair(id, rng.Intn(2) == 0)
				for k, r := range regs {
					ents[k][id].Set(rng.Uint64()) // the old one changes on its way out
					r.DeleteEntity(id)
					if err := r.Add(pair[k]); err != nil {
						t.Fatal(err)
					}
					ents[k][id] = pair[k]
				}
			case op == 2 && rng.Intn(40) == 0:
				// Restore: half the entities survive as new objects.
				var entries [2][]RestoreEntry
				next := [2]map[int64]*reportEntity{{}, {}}
				for keep := range ents[0] {
					if rng.Intn(2) == 0 {
						continue
					}
					pair := newPair(keep, rng.Intn(2) == 0)
					for k := range regs {
						entries[k] = append(entries[k], RestoreEntry{Entity: pair[k]})
						next[k][keep] = pair[k]
					}
				}
				for k, r := range regs {
					if err := r.ReplaceWithoutHooks(entries[k]); err != nil {
						t.Fatal(err)
					}
					ents[k] = next[k]
				}
			default:
				v := rng.Uint64() % 3 // often the value it already has
				for k := range regs {
					ents[k][id].Set(v)
				}
			}
		}
		got, want := flushAll(t, regs[0]), flushAll(t, regs[1])
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("step %d: reporting registry flushed %+v, polled registry %+v", step, got, want)
		}
		for id, e := range ents[0] {
			d0, m0, _ := e.state()
			d1, m1, _ := ents[1][id].state()
			if d0 != d1 || m0 != m1 {
				t.Fatalf("step %d: entity %d dirty/lastMask = %d/%d, polled entity %d/%d", step, id, d0, m0, d1, m1)
			}
		}
	}
	if regs[0].polled == nil || len(regs[0].polled) != 0 || regs[1].polled != nil || len(regs[1].reporters) != 0 {
		t.Fatalf("index state: reporting polled=%v, polled registry polled=%v reporters=%d", regs[0].polled, regs[1].polled, len(regs[1].reporters))
	}
}

// TestDirtyReportersIdleCostNothing checks which entities a flush visits: all
// of them once after their spawn, then only the changed one, once more on the
// following flush (which resets its flush mask) and never while it is clean.
func TestDirtyReportersIdleCostNothing(t *testing.T) {
	r := NewRegistry()
	ents := make([]*reportEntity, 200)
	for i := range ents {
		ents[i] = &reportEntity{id: int64(i + 1), accept: true}
		if err := r.Add(ents[i]); err != nil {
			t.Fatal(err)
		}
	}
	calls := func() (total int) {
		for _, e := range ents {
			_, _, n := e.state()
			total += n
		}
		return total
	}
	if got := flushAll(t, r); len(got.Spawns) != len(ents) || len(got.Deltas) != 0 || calls() != 0 {
		t.Fatalf("spawn flush: %d spawns, %d deltas, %d FlushUpdate calls", len(got.Spawns), len(got.Deltas), calls())
	}
	if got := flushAll(t, r); len(got.Deltas) != 0 || calls() != len(ents) {
		t.Fatalf("flush after spawn: %d deltas, %d FlushUpdate calls, want 0 and %d", len(got.Deltas), calls(), len(ents))
	}
	flushAll(t, r)
	flushAll(t, r)
	if calls() != len(ents) {
		t.Fatalf("idle flushes called FlushUpdate %d times", calls()-len(ents))
	}

	ents[7].Set(42)
	ents[7].Set(43)
	if got := flushAll(t, r); len(got.Deltas) != 1 || got.Deltas[8] == "" || calls() != len(ents)+1 {
		t.Fatalf("flush after a change: deltas %v, %d FlushUpdate calls", got.Deltas, calls()-len(ents))
	}
	if _, mask, _ := ents[7].state(); mask != 1 {
		t.Fatalf("last flush mask = %d after a delta, want 1", mask)
	}
	if got := flushAll(t, r); len(got.Deltas) != 0 || calls() != len(ents)+2 {
		t.Fatalf("flush after the delta: deltas %v, %d FlushUpdate calls", got.Deltas, calls()-len(ents))
	}
	if _, mask, _ := ents[7].state(); mask != 0 {
		t.Fatalf("last flush mask = %d on the first clean tick, want 0", mask)
	}
	flushAll(t, r)
	if calls() != len(ents)+2 {
		t.Fatalf("a clean entity was polled again")
	}
}

// TestDirtyReportersMixWithPolledEntities registers reporting entities beside
// ones that decline the handle and ones that do not implement DirtyReporter,
// before and after the first reporting entity appears.
func TestDirtyReportersMixWithPolledEntities(t *testing.T) {
	r := NewRegistry()
	early := &reportEntity{id: 1}
	plain := &plainEntity{id: 2}
	if err := r.Add(early); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(plain); err != nil {
		t.Fatal(err)
	}
	reporting := &reportEntity{id: 3, accept: true}
	late := &reportEntity{id: 4}
	if err := r.Add(reporting); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(late); err != nil {
		t.Fatal(err)
	}
	flushAll(t, r)
	flushAll(t, r)
	for _, e := range []*reportEntity{early, reporting, late} {
		e.Set(9)
	}
	plain.pending = []byte("p")
	if got := flushAll(t, r); len(got.Deltas) != 4 {
		t.Fatalf("deltas = %v, want one per entity", got.Deltas)
	}
	plain.pending = nil
	flushAll(t, r)
	_, _, before := early.state()
	flushAll(t, r)
	if _, _, after := early.state(); after != before+1 {
		t.Fatal("an entity that declined the handle must be polled every flush")
	}
	_, _, before = reporting.state()
	flushAll(t, r)
	if _, _, after := reporting.state(); after != before {
		t.Fatal("a clean reporting entity was polled")
	}

	r.DeleteEntity(early.id)
	r.DeleteEntity(reporting.id)
	reporting.Set(10) // a deleted entity's handle is retired
	if n := len(r.dirty.pending); n != 0 {
		t.Fatalf("%d handles queued after deleting the only dirty reporter", n)
	}
	if got := flushAll(t, r); len(got.Deltas) != 0 || !reflect.DeepEqual(got.Removals, []int64{1, 3}) {
		t.Fatalf("after deletes: %+v", got)
	}
}

type plainEntity struct {
	id      int64
	pending []byte
}

func (e *plainEntity) EntityID() int64              { return e.id }
func (e *plainEntity) TypeName() string             { return "plain" }
func (e *plainEntity) Position() (float32, float32) { return 0, 0 }
func (e *plainEntity) IsGlobal() bool               { return false }
func (e *plainEntity) FlushUpdate() ([]byte, error) { return e.pending, nil }
func (e *plainEntity) FullUpdate() ([]byte, error)  { return []byte("full"), nil }

// TestDirtyReportersSurviveFlushError fails one entity's FlushUpdate: the
// entities queued with it must still be flushed by a later FlushAll.
func TestDirtyReportersSurviveFlushError(t *testing.T) {
	r := NewRegistry()
	ents := make([]*reportEntity, 8)
	for i := range ents {
		ents[i] = &reportEntity{id: int64(i + 1), accept: true}
		if err := r.Add(ents[i]); err != nil {
			t.Fatal(err)
		}
	}
	flushAll(t, r)
	flushAll(t, r)
	for _, e := range ents {
		e.Set(5)
	}
	boom := errors.New("boom")
	ents[3].mu.Lock()
	ents[3].flushErr = boom
	ents[3].mu.Unlock()
	res, err := r.FlushAll()
	if !errors.Is(err, boom) {
		t.Fatalf("FlushAll error = %v, want boom", err)
	}
	delivered := map[int64]bool{}
	for _, id := range res.DeltaIDs {
		delivered[id] = true
	}
	ents[3].mu.Lock()
	ents[3].flushErr = nil
	ents[3].mu.Unlock()
	for id := range flushAll(t, r).Deltas {
		if delivered[id] {
			t.Fatalf("entity %d delivered twice", id)
		}
		delivered[id] = true
	}
	if len(delivered) != len(ents) {
		t.Fatalf("delivered %d of %d changed entities across the failed flush", len(delivered), len(ents))
	}
}

// TestDirtyReportersConcurrentSetters changes entities from other goroutines
// while the registry flushes. Once the writers stop, the last delta of every
// entity must carry its final value: no change may be lost between an
// entity's flush and its next mark.
func TestDirtyReportersConcurrentSetters(t *testing.T) {
	r := NewRegistry()
	ents := make([]*reportEntity, 16)
	for i := range ents {
		ents[i] = &reportEntity{id: int64(i + 1), accept: true}
		if err := r.Add(ents[i]); err != nil {
			t.Fatal(err)
		}
	}
	last := map[int64]uint64{}
	record := func() int {
		res, err := r.FlushAll()
		if err != nil {
			t.Error(err)
		}
		for i, id := range res.DeltaIDs {
			last[id] = binary.LittleEndian.Uint64(res.Deltas[i])
		}
		return len(res.DeltaIDs)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for v := uint64(1); !stop.Load(); v++ {
				ents[rng.Intn(len(ents))].Set(v<<8 | uint64(w))
			}
		}(w)
	}
	for i := 0; i < 3000; i++ {
		record()
	}
	stop.Store(true)
	wg.Wait()
	for i := 0; record() != 0 || i < 2; i++ {
	}
	for _, e := range ents {
		e.mu.Lock()
		value, dirty := e.value, e.dirty
		e.mu.Unlock()
		if dirty != 0 || last[e.id] != value {
			t.Fatalf("entity %d: value %d, last delta %d, dirty %d", e.id, value, last[e.id], dirty)
		}
	}
	if n := len(r.dirty.pending); n != 0 {
		t.Fatalf("%d handles still queued once every entity is clean", n)
	}
}
