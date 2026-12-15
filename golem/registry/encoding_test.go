package registry

import (
	"encoding/binary"
	"testing"
)

type encodedReport struct{ reportEntity }

func (e *encodedReport) BindDirtyHandle(h *DirtyHandle) bool {
	e.handle = h
	h.SetDeltaAppender(func(dst []byte) ([]byte, bool) {
		b, err := e.FlushUpdate()
		if err != nil {
			panic(err)
		}
		return append(dst, b...), e.id%2 == 0
	})
	return true
}

func TestEncodedFlushOrderAndRearm(t *testing.T) {
	r := NewRegistry()
	var buf FlushBuffer
	entities := make([]encodedReport, 2500)
	for i := range entities {
		e := &entities[i]
		e.id = int64(i + 1)
		e.Set(uint64(i + 1))
		if err := r.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	result, err := r.FlushAllInto(&buf)
	if err != nil || len(result.Spawns) != len(entities) || len(result.Deltas) != 0 {
		t.Fatal("initial spawn", err)
	}
	r.DeleteEntity(47)
	r.DeleteEntity(2500)
	for pass := range 5 {
		if pass > 0 {
			for i := range entities {
				entities[i].Set(uint64(i + 1 + pass))
			}
		}
		got, err := r.FlushAllInto(&buf)
		if err != nil || len(got.Deltas) != 2498 || len(buf.Public) != 2498 {
			t.Fatalf("pass %d size %d, %v", pass, len(got.Deltas), err)
		}
		for i, id := range got.DeltaIDs {
			want := i + 1
			if want >= 47 {
				want++
			}
			if id != int64(want) || binary.LittleEndian.Uint64(got.Deltas[i]) != uint64(want+pass) || buf.Public[i] != (id%2 == 0) {
				t.Fatalf("pass %d item %d, id %d", pass, i, id)
			}
		}
	}
	if got, err := r.FlushAllInto(&buf); err != nil || len(got.Deltas) != 0 {
		t.Fatal("clean poll", err)
	}
	if len(r.AppendAll(nil)) != 2498 {
		t.Fatal("stale registration")
	}
	for _, e := range r.AppendAll(nil) {
		if e.EntityID() == 47 || e.EntityID() == 2500 {
			t.Fatal("removed entity retained")
		}
	}
}
