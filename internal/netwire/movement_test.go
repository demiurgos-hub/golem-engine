package netwire

import "testing"

func TestMovementBatch(t *testing.T) {
	for _, tc := range []struct {
		batch, sample uint64
		want          uint16
	}{{99, 0, 0}, {9, 9, 1}, {1<<32 + 1, 1<<32 - 1, 3}, {65535, 2, 65534}, {65535, 1, 65535}, {1, 2, 65535}} {
		if got := MovementAge(tc.batch, tc.sample); got != tc.want {
			t.Fatal(tc, got)
		}
	}
	b := FinishMovementBatch([]byte{0, 1, 0, 1, 7, 0, 2, 0, 2, 8, 9}, 1<<32)
	frames, lo, timed := SplitMovementBatch(b)
	if !timed || lo != 0 {
		t.Fatal("rollover")
	}
	for i := 1; i <= 2; i++ {
		f, r, a, ok := NextMovementRecord(frames, i == 1)
		if !ok || len(f) != i || a != uint16(i) {
			t.Fatal(i)
		}
		frames = r
	}
	if len(frames) != 0 {
		t.Fatal(frames)
	}
	for _, bad := range [][]byte{{}, {0, 1}, {0, 1, 0, 0}, {0, 1, 0, 3, 1}, {0, 1, 128, 1, 1}} {
		if _, _, _, ok := NextMovementRecord(bad, false); ok {
			t.Fatal(bad)
		}
	}
}
