package pb

import (
	"math"
	"testing"
)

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
