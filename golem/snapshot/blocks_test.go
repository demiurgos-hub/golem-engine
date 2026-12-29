package snapshot

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestGameBlocks(t *testing.T) {
	rs := goldenRecords()
	links := []AuthorityLink{{1, 300}}
	blocks := Blocks{"z": {3, 4}, "a": {0, 1, 2}}
	b, err := EncodeWithBlocks(rs, links, blocks, "x", true)
	if err != nil || b[4] != 4 {
		t.Fatal(err)
	}
	if _, err := Decode(b, "x"); err == nil {
		t.Fatal("lost blocks")
	}
	if _, _, err := DecodePartition(b, "x"); err == nil {
		t.Fatal("lost blocks")
	}
	r, l, got, err := DecodeAll(b, "x", true)
	if err != nil || !reflect.DeepEqual(r, rs) || !reflect.DeepEqual(l, links) || !reflect.DeepEqual(got, blocks) {
		t.Fatal(r, l, got, err)
	}
	for i := range b {
		if _, _, _, err := DecodeAll(b[:i], "x", true); err == nil {
			t.Fatal(i)
		}
	}
	if !bytes.HasSuffix(b, []byte{2, 1, 'a', 3, 0, 1, 2, 1, 'z', 2, 3, 4}) {
		t.Fatal("block order")
	}
	b[len(b)-4] = 'a'
	if _, _, _, err := DecodeAll(b, "x", true); err == nil {
		t.Fatal("duplicate key")
	}
	b[len(b)-1] = 7
	if got["z"][1] != 4 {
		t.Fatal("borrowed bytes")
	}
	for _, key := range []string{"", string([]byte{255}), strings.Repeat("x", 256)} {
		if _, err := EncodeWithBlocks(nil, nil, Blocks{key: nil}, "x", false); err == nil {
			t.Fatal(key)
		}
	}
	if CheckBlock("x", 1, 0, MaxBlockBytes) == nil || CheckBlock("x", 0, MaxBlocks, 0) == nil {
		t.Fatal("budgets")
	}
	rs[0].Space = 4
	b, err = EncodeWithBlocks(rs, nil, blocks, "x", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := DecodeAll(b, "x", true); err == nil {
		t.Fatal("nonzero space")
	}
	r, _, _, err = DecodeAll(b, "x", false)
	if err != nil || r[0].Space != 4 {
		t.Fatal(err)
	}
}
