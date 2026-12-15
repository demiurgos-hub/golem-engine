package golem

import (
	"math/bits"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// Only deltas certified public by the generated encoder enter this table.
// No recipient lookup, owner check or re-encoding is needed for them.
type streamIndex struct {
	slots  []int
	ids    []int64
	frames [][]byte
}

func (t *streamIndex) build(result registry.FlushResult, public []bool, wrap func([]byte, []byte) []byte) {
	t.ids = result.DeltaIDs
	n := len(t.ids)
	size := 1 << bits.Len(uint(n)*2)
	t.slots = slices.Grow(t.slots[:0], size)[:size]
	clear(t.slots)
	clear(t.frames)
	t.frames = slices.Grow(t.frames[:0], n)[:n]
	// Blocks are immutable after enqueue and never recycled while the
	// network may retain a slice. Bound retention by a slow connection.
	var block []byte
	for i, id := range t.ids {
		if !public[i] {
			continue
		}
		data := result.Deltas[i]
		if cap(block)-len(block) < len(data)+6 {
			block = make([]byte, 0, max(len(data)+6, min(16384, (n-i)*32)))
		}
		start := len(block)
		block = wrap(block, data)
		t.frames[i] = block[start:len(block):len(block)]
		mask := size - 1
		slot := int(uint64(id)^(uint64(id)>>16)^(uint64(id)>>32)) & mask
		for t.slots[slot] != 0 {
			slot = (slot + 1) & mask
		}
		t.slots[slot] = i + 1
	}
}

func (t *streamIndex) lookup(id int64) []byte {
	mask := len(t.slots) - 1
	for slot := int(uint64(id)^(uint64(id)>>16)^(uint64(id)>>32)) & mask; ; slot = (slot + 1) & mask {
		i := t.slots[slot]
		if i == 0 {
			return nil
		}
		if t.ids[i-1] == id {
			return t.frames[i-1]
		}
	}
}
