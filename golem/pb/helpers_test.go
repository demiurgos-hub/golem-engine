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

func TestPutScalarsMatchAppend(t *testing.T) {
	var buf [64]byte
	check := func(name string, got, want []byte) {
		t.Helper()
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: got %x, want %x", name, got, want)
		}
	}
	for _, v := range []int32{0, 1, -1, 127, 128, -128, math.MinInt32, math.MaxInt32} {
		n := PutInt32(buf[:], 0, v)
		check("Int32", buf[:n], AppendInt32(nil, v))
		n = PutSint32(buf[:], 0, v)
		check("Sint32", buf[:n], AppendSint32(nil, v))
	}
	for _, v := range []int64{0, 1, -1, 127, 128, -128, math.MinInt64, math.MaxInt64} {
		n := PutInt64(buf[:], 0, v)
		check("Int64", buf[:n], AppendInt64(nil, v))
		n = PutSint64(buf[:], 0, v)
		check("Sint64", buf[:n], AppendSint64(nil, v))
	}
	for _, v := range []uint32{0, 1, 127, 128, 16384, math.MaxUint32} {
		n := PutUint32(buf[:], 0, v)
		check("Uint32", buf[:n], AppendUint32(nil, v))
	}
	for _, v := range []uint64{0, 1, 127, 128, 16384, math.MaxUint64} {
		n := PutUint64(buf[:], 0, v)
		check("Uint64", buf[:n], AppendUint64(nil, v))
	}
	for _, v := range []bool{false, true} {
		n := PutBool(buf[:], 0, v)
		check("Bool", buf[:n], AppendBool(nil, v))
	}
	for _, v := range []float32{0, -1.5, 42.25, float32(math.Copysign(0, -1))} {
		n := PutFloat32(buf[:], 0, v)
		check("Float32", buf[:n], AppendFloat32(nil, v))
	}
	for _, v := range []float64{0, -1.5, 42.25, math.Copysign(0, -1)} {
		n := PutFloat64(buf[:], 0, v)
		check("Float64", buf[:n], AppendFloat64(nil, v))
	}
}
