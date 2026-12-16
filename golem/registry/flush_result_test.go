package registry

import (
	"slices"
	"testing"
)

func TestPendingRemovalRevisionFollowsFirstDeletion(t *testing.T) {
	for _, replacement := range []uint64{0, 40} {
		r := NewRegistry()
		if err := r.Add(revisionTestEntity{revision: 20}); err != nil {
			t.Fatal(err)
		}
		flushAll(t, r)
		r.DeleteEntity(1)
		if err := r.Add(revisionTestEntity{revision: replacement}); err != nil {
			t.Fatal(err)
		}
		r.DeleteEntity(1)
		if rev, ok := r.PendingRemovalRevision(1); !ok || rev != 21 {
			t.Errorf("replacement at %d: pending deletion = %d, %v, want 21, true", replacement, rev, ok)
		}
		result, err := r.FlushAll()
		if err != nil || !slices.Equal(result.Removals, []int64{1, 1}) ||
			!slices.Equal(result.RemovalRevisions, []uint64{21, replacement + 1}) {
			t.Fatalf("queued deletions changed: %+v, %v", result, err)
		}
		if _, ok := r.PendingRemovalRevision(1); ok {
			t.Fatal("flushed deletions still pending")
		}
	}
}

func TestRemovalResultSurvivesNextDeletion(t *testing.T) {
	r := NewRegistry()
	for _, e := range []Entity{revisionTestEntity{revision: 7}, &reportEntity{id: 2}} {
		if err := r.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	flushAll(t, r)
	r.DeleteEntity(1)
	res, err := r.FlushAll()
	if err != nil {
		t.Fatal(err)
	}
	r.DeleteEntity(2)
	if _, ok := r.PendingRemovalRevision(1); ok {
		t.Fatal("flushed removal is still pending")
	}
	if rev, ok := r.PendingRemovalRevision(2); !ok || rev != 1 {
		t.Fatalf("pending removal = %d, %v", rev, ok)
	}
	if !slices.Equal(res.Removals, []int64{1}) || !slices.Equal(res.RemovalRevisions, []uint64{8}) {
		t.Fatalf("first removal changed: %+v", res)
	}
	next, err := r.FlushAll()
	if _, ok := r.PendingRemovalRevision(2); ok {
		t.Fatal("pending removal survived its flush")
	}
	if err != nil || !slices.Equal(next.Removals, []int64{2}) || !slices.Equal(next.RemovalRevisions, []uint64{1}) {
		t.Fatalf("second removal: %+v, %v", next, err)
	}
}

type directSlotReporter struct{ *reportEntity }

func (e *directSlotReporter) Golem_DirectFlushSelf() any { return e }
func (e *directSlotReporter) Golem_AppendFlushUpdate(dst []byte, h *DirtyHandle) ([]byte, uint64, error) {
	data, err := e.FlushUpdate()
	if len(data) == 0 {
		h.ClearQueued()
	}
	return append(dst, data...), e.lastMask, err
}
func (e *directSlotReporter) Golem_AppendDeltaMask([]byte, uint64) ([]byte, error) {
	panic("unexpected owner mask")
}

func TestWrappedFlushSlotBounds(t *testing.T) {
	for _, direct := range []bool{false, true} {
		r := NewRegistry()
		reporter := &reportEntity{id: 1, accept: true}
		var entity Entity = reporter
		if direct {
			entity = &directSlotReporter{reporter}
		}
		if err := r.Add(entity); err != nil {
			t.Fatal(err)
		}
		flushAll(t, r)
		for i, slot := range []uint32{1, 2, 1 << 31, unboundInterestSlot} {
			r.SetInterestSlot(1, slot)
			reporter.Set(uint64(i + 1))
			var result FlushResult
			var hot [2]SlotDeltaHot
			_, meta, n, err := r.FlushAllWrappedInto(&result, make([]byte, 0, 64), 1, true, hot[:], nil, nil)
			if err != nil || n != 1 || len(result.Deltas) != 1 {
				t.Fatalf("direct=%v slot=%d: count %d, %v", direct, slot, n, err)
			}
			if direct && len(result.Deltas[0]) != cap(result.Deltas[0]) {
				t.Error("raw delta can overwrite the next frame")
			}
			if slot == 1 {
				if hot[1].AuthLenFlags == 0 || len(meta) != 0 {
					t.Fatalf("direct=%v: last slot unused: %+v, meta %+v", direct, hot, meta)
				}
			} else if hot != [2]SlotDeltaHot{} || len(meta) != 1 || meta[0].ID != 1 || meta[0].InterestSlot != slot {
				t.Fatalf("direct=%v slot=%d: expected fallback, got %+v and %+v", direct, slot, hot, meta)
			}
		}
	}
}

func TestReadStructEventsAppends(t *testing.T) {
	r := NewRegistry()
	start := r.StructVersion()
	for id := int64(1); id <= maxStructLog+1; id++ {
		if err := r.Add(&reportEntity{id: id}); err != nil {
			t.Fatal(err)
		}
	}
	end := r.StructVersion()
	for _, tc := range []struct {
		since   uint64
		covered bool
		count   int
	}{{start, false, 0}, {end + 1, false, 0}, {end, true, 0}, {end - 2, true, 2}} {
		prefix := StructEvent{ID: -1}
		dst := make([]StructEvent, 1, 3)
		dst[0] = prefix
		got, version, covered := r.ReadStructEvents(tc.since, dst)
		if version != end || covered != tc.covered || len(got) != 1+tc.count || got[0] != prefix {
			t.Errorf("since %d: events %v version %d covered %v", tc.since, got, version, covered)
			continue
		}
		for i, ev := range got[1:] {
			if ev.Kind != StructAdded || ev.ID != int64(maxStructLog+i) {
				t.Errorf("event %d: %+v", i, ev)
			}
		}
	}
}

type directCompactSlotReporter struct {
	*reportEntity
	compact []byte
}

func (e *directCompactSlotReporter) Golem_DirectFlushSelf() any { return e }
func (e *directCompactSlotReporter) Golem_AppendCompactFlushUpdate(dst []byte, h *DirtyHandle) ([]byte, uint64, error) {
	data, err := e.FlushUpdate()
	if len(data) == 0 {
		h.ClearQueued()
		return dst, 0, err
	}
	payload := e.compact
	if payload == nil {
		payload = data
	}
	return append(dst, payload...), e.lastMask, err
}
func (e *directCompactSlotReporter) Golem_AppendCompactDeltaMask(dst []byte, mask uint64) ([]byte, error) {
	return append(dst, e.compact...), nil
}

func TestCompactFlushSlotBoundsAndOversizeFallback(t *testing.T) {
	r := NewRegistry()
	reporter := &reportEntity{id: 1, accept: true}
	entity := &directCompactSlotReporter{reportEntity: reporter, compact: []byte("compact")}
	if err := r.Add(entity); err != nil {
		t.Fatal(err)
	}
	flushAll(t, r)
	for i, slot := range []uint32{1, 2, 1 << 31, unboundInterestSlot} {
		r.SetInterestSlot(1, slot)
		reporter.Set(uint64(i + 1))
		var result FlushResult
		var hot [2]SlotCompactHot
		gen := uint32(i + 1)
		slab, meta, n, err := r.FlushAllCompactInto(&result, make([]byte, 0, 64), 100, true, gen, hot[:], nil, nil)
		if err != nil || n != 1 || len(result.DeltaIDs) != 1 || result.DeltaIDs[0] != 1 {
			t.Fatalf("slot=%d: count=%d deltaIDs=%v err=%v", slot, n, result.DeltaIDs, err)
		}
		if slot == 1 {
			if hot[1].Gen != gen || hot[1].ID != 1 || hot[1].Mask != uint64(i+1) || len(meta) != 0 {
				t.Fatalf("slot=1: hot=%+v meta=%+v", hot[1], meta)
			}
			fLen := hot[1].AuthLenFlags & SlotDeltaLenMask
			if got := slab[hot[1].AuthOff+4 : hot[1].AuthOff+fLen]; string(got) != "compact" {
				t.Fatalf("slab compact payload = %q, want compact", got)
			}
		} else if hot[0].Gen != 0 || hot[1].Gen != 0 || len(meta) != 1 || meta[0].ID != 1 || meta[0].InterestSlot != slot {
			t.Fatalf("slot=%d: expected meta fallback, got hot=%+v meta=%+v", slot, hot, meta)
		}
	}

	// Oversized compact payload flags SlotCompactFallback without leaving bytes in slab.
	r.SetInterestSlot(1, 1)
	reporter.Set(99)
	var result FlushResult
	var hot [2]SlotCompactHot
	slab, _, n, err := r.FlushAllCompactInto(&result, make([]byte, 0, 64), 4, false, 50, hot[:], nil, nil)
	if err != nil || n != 1 {
		t.Fatalf("oversize: count=%d err=%v", n, err)
	}
	if hot[1].Gen != 50 || hot[1].AuthLenFlags&SlotCompactFallback == 0 || len(slab) != 0 {
		t.Fatalf("oversize: hot=%+v slabLen=%d", hot[1], len(slab))
	}
}
