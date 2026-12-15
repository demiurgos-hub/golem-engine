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
	index.build(result, []bool{true, false, true}, wrap)
	if old[1] != 7 {
		t.Fatal("reused a queued frame")
	}
}
