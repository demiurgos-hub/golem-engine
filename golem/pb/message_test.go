package pb

import (
	"bytes"
	"testing"
)

func TestMessageLength(t *testing.T) {
	for _, n := range []int{0, 1, 127, 128, 255, 16383, 16384, 500000} {
		payload := bytes.Repeat([]byte{0x9a}, n)
		var w, ref Writer
		w.Reset([]byte{1, 2})
		start := w.BeginMessage(1000)
		w.Raw(payload)
		w.EndMessage(start)
		ref.Reset([]byte{1, 2})
		ref.Tag(1000, 2).Bytes(payload)
		if !bytes.Equal(w.Finish(), ref.Finish()) {
			t.Fatalf("length %d", n)
		}
	}
}
