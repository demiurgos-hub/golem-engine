package snapshot

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func TestPartitionCodec(t *testing.T) {
	records := goldenRecords()
	links := []AuthorityLink{{1, 300}}
	data, err := EncodePartition(records, links, "fp")
	if err != nil || data[4] != 3 {
		t.Fatal(err)
	}
	if _, err := Decode(data, "fp"); err == nil {
		t.Fatal("dropped links")
	}
	path := filepath.Join(t.TempDir(), "world")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if fp, err := ReadFingerprint(path); err != nil || fp != "fp" {
		t.Fatal(fp, err)
	}
	if _, _, err := DecodePartition(data, "bad"); !errors.Is(err, ErrFingerprintMismatch) {
		t.Fatal(err)
	}
	got, g, err := DecodePartition(data, "fp")
	if err != nil || !reflect.DeepEqual(got, records) || !reflect.DeepEqual(g, links) {
		t.Fatal(got, g, err)
	}
	for i := range data {
		if _, _, err := DecodePartition(data[:i], "fp"); err == nil {
			t.Fatalf("truncation %d", i)
		}
	}
	if _, _, err := DecodePartition(append(data, 0), "fp"); err == nil {
		t.Fatal("trailing bytes")
	}
	data, err = EncodePartition(records, nil, "fp")
	if err != nil || data[4] != 1 {
		t.Fatal(err)
	}
	if _, _, err := DecodePartition(data, "fp"); err != nil {
		t.Fatal(err)
	}
	records[0].Space = 4
	if _, _, err := DecodePartition(encode(records, "fp", 1), "fp"); err == nil {
		t.Fatal("space accepted")
	}
}

func TestPartitionRejectsInvalidLinks(t *testing.T) {
	records := append(goldenRecords(), Record{EntityID: 3, TypeName: "Third"}, Record{EntityID: 4, TypeName: "Fourth"})
	for _, links := range [][]AuthorityLink{
		{{1, 1}}, {{1, 2}}, {{0, 1}}, {{1, 300}, {3, 300}}, {{1, 300}, {300, 3}}, {{300, 3}, {1, 300}}, {{1, 300}, {1, 300}},
	} {
		if _, err := EncodePartition(records, links, "fp"); err == nil {
			t.Fatal(links)
		}
		data := encodeFile(records, links, "fp", 0, 3)
		if _, _, err := DecodePartition(data, "fp"); err == nil {
			t.Fatal(links)
		}
	}
	if _, err := EncodePartition(append(records, records[0]), nil, "fp"); err == nil {
		t.Fatal("duplicate id")
	}
}

type borrowedState struct {
	captureTestEntity
	buf []byte
}

func (e *borrowedState) FullUpdate() ([]byte, error) { return e.buf, nil }

func TestFreezeDetachesBuffersAndCacheScratch(t *testing.T) {
	for _, cache := range []*RecordCache{nil, new(RecordCache)} {
		e := &borrowedState{captureTestEntity{id: 1}, []byte("original")}
		entities := []registry.IncarnatedEntity{{SpacedEntity: registry.SpacedEntity{Entity: e}, Incarnation: 1}}
		first, err := Freeze(entities, cache)
		if err != nil {
			t.Fatal(err)
		}
		e.buf[0] = 'x'
		if _, err := Freeze(entities, cache); err != nil {
			t.Fatal(err)
		}
		if string(first[0].StateData) != "original" {
			t.Fatal(first)
		}
	}
}
