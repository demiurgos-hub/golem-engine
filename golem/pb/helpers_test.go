package pb

import (
	"bytes"
	"math"
	"testing"
)

func TestPatchFramedHeaderMatchesWriter(t *testing.T) {
	for _, field := range []int{1, 2, 7, 15, 16, 200} {
		for _, size := range []int{0, 1, 21, 127, 128, 129, 16384} {
			payload := bytes.Repeat([]byte{0x5a}, size)
			w := &Writer{}
			w.Tag(field, 2).Bytes(payload)
			want := w.Finish()

			dst := []byte("prefix:")
			start := len(dst)
			dst = append(dst, byte(field<<3|2), 0)
			dst = append(dst, payload...)
			dst = PatchFramedHeader(dst, start, field)
			got := dst[start:]
			if !bytes.Equal(got, want) {
				t.Fatalf("field=%d size=%d: got len=%d (%x), want len=%d (%x)", field, size, len(got), got[:min(16, len(got))], len(want), want[:min(16, len(want))])
			}
		}
	}
}

func TestFloatBitsEqualFollowsTheWire(t *testing.T) {
	negZero32, nan32 := float32(math.Copysign(0, -1)), float32(math.NaN())
	if Float32BitsEqual(0, negZero32) || !Float32BitsEqual(negZero32, negZero32) || !Float32BitsEqual(nan32, nan32) || !Float32BitsEqual(1.5, 1.5) || Float32BitsEqual(1, 2) {
		t.Fatal("Float32BitsEqual")
	}
	otherNaN := math.Float32frombits(math.Float32bits(nan32) ^ 1)
	if Float32BitsEqual(nan32, otherNaN) {
		t.Fatal("NaNs with different payloads encode differently")
	}
	if Float64BitsEqual(0, math.Copysign(0, -1)) || !Float64BitsEqual(math.NaN(), math.NaN()) || Float64BitsEqual(1, 2) {
		t.Fatal("Float64BitsEqual")
	}
}
