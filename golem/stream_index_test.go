package golem

import (
	"bytes"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func TestStreamIndexIsolation(t *testing.T) {
	var index streamIndex
	wrap := func(b, d []byte) []byte { return append(append(b, 88), d...) }
	result := registry.FlushResult{SpawnIDs: []int64{12}, DeltaIDs: []int64{0, -1, 1 << 52}, Deltas: [][]byte{{7}, {8}, {9}}}
	index.build(result, []bool{true, false, true}, wrap)
	old, ok := index.lookup(0)
	if !ok || !bytes.Equal(old, []byte{88, 7}) {
		t.Fatal("public", old)
	}
	for _, id := range []int64{12, -1} {
		if frame, ok := index.lookup(id); ok || frame != nil {
			t.Fatalf("shared private or spawn %d", id)
		}
	}
	if frame, ok := index.lookup(1 << 52); !ok || !bytes.Equal(frame, []byte{88, 9}) {
		t.Fatal("collision", frame)
	}
	if frame, ok := index.lookup(999); !ok || frame != nil {
		t.Fatal("absent", frame)
	}
	result.Deltas[0][0] = 42
	if old[1] != 7 {
		t.Fatal("aliased raw delta")
	}
}

func TestStreamIndexDenseAndSparse(t *testing.T) {
	var index streamIndex
	for _, last := range []int64{7, 1 << 40, -44, 8} {
		r := registry.FlushResult{SpawnIDs: []int64{3}, DeltaIDs: []int64{0, 3, 4, last}, Deltas: [][]byte{{5}, {6}, {7}, {8}}}
		index.build(r, []bool{true, true, false, true}, appendEntityUpdate)
		for _, id := range []int64{3, 4} {
			if d, ok := index.lookup(id); ok || d != nil {
				t.Fatalf("shared %v", id)
			}
		}
		if d, ok := index.lookup(last); !ok || !bytes.Equal(d, WrapEntityUpdate([]byte{8})) {
			t.Fatal("missing public frame")
		}
		for _, id := range []int64{1, 2, -1, 1 << 49} {
			if d, ok := index.lookup(id); !ok || d != nil {
				t.Fatalf("stale frame for %d", id)
			}
		}
	}
}
