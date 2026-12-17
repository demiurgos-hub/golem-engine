package codegen

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestDirectCompactEncoderWireParityAndZeroAlloc verifies that generated
// Golem_AppendCompactFlushUpdate and Golem_AppendCompactDeltaMask match
// canonical protobuf compact encoding byte-for-byte across 3D fixed-scalar,
// string/bytes, owner-only, and collection entities, and allocate zero heap
// bytes when appending into a caller-supplied slab.
func TestDirectCompactEncoderWireParityAndZeroAlloc(t *testing.T) {
	dir := t.TempDir()
	writeConsumerFile(t, dir, "golem.yaml", `
simulation:
  dimensions: 3
proto:
  package: compacttest
  out: generated/entities.proto
integrations:
  go-server:
    out: generated
    package: generated
`)
	writeConsumerFile(t, dir, "schemas/entities/scalar.yaml", `
entity: Scalar
vars:
  hp: { type: int32, tag: 1 }
  delta_s: { type: sint32, tag: 2 }
  big: { type: int64, tag: 3 }
  flag: { type: bool, tag: 4, visibility: owner }
  score: { type: double, tag: 5 }
`)
	writeConsumerFile(t, dir, "schemas/entities/texted.yaml", `
entity: Texted
vars:
  name: { type: string, tag: 1 }
  blob: { type: bytes, tag: 2 }
  hp: { type: int32, tag: 3 }
`)
	writeConsumerFile(t, dir, "schemas/entities/listed.yaml", `
entity: Listed
vars:
  tags: { type: list<string>, tag: 1 }
  hp: { type: int32, tag: 2 }
`)
	if err := Bake(dir); err != nil {
		t.Fatalf("Bake: %v", err)
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, dir, "go.mod", fmt.Sprintf(`module compacttest
go 1.25.4
require github.com/demiurgos-hub/golem-engine v0.0.0
replace github.com/demiurgos-hub/golem-engine => %q
replace github.com/demiurgos-hub/golem-engine/golem/collision => %q
replace github.com/demiurgos-hub/golem-engine/golem/nav => %q
replace github.com/demiurgos-hub/golem-engine/golem/physics3d => %q
`, filepath.ToSlash(root), filepath.ToSlash(filepath.Join(root, "golem/collision")), filepath.ToSlash(filepath.Join(root, "golem/nav")), filepath.ToSlash(filepath.Join(root, "golem/physics3d"))))
	writeConsumerFile(t, dir, "generated/compact_parity_test.go", `package generated

import (
	"bytes"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/pb"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func canonicalCompactScalar(s *SyncedScalar, mask uint64) []byte {
	s.mu.Lock()
	d := s.deltaFromMaskLocked(mask)
	id, rev := s.entityID, s.revision
	s.mu.Unlock()
	d.EntityId, d.Revision = 0, 0
	w := &pb.Writer{}
	w.Int64(id)
	w.Uint64(rev)
	w.Uint64(mask)
	w.Raw(d.Marshal())
	return w.Finish()
}

func canonicalCompactTexted(s *SyncedTexted, mask uint64) []byte {
	s.mu.Lock()
	d := s.deltaFromMaskLocked(mask)
	id, rev := s.entityID, s.revision
	s.mu.Unlock()
	d.EntityId, d.Revision = 0, 0
	w := &pb.Writer{}
	w.Int64(id)
	w.Uint64(rev)
	w.Uint64(mask)
	w.Raw(d.Marshal())
	return w.Finish()
}

func canonicalCompactListed(s *SyncedListed, mask uint64) []byte {
	s.mu.Lock()
	d := s.deltaFromMaskLocked(mask)
	id, rev := s.entityID, s.revision
	s.mu.Unlock()
	d.EntityId, d.Revision = 0, 0
	w := &pb.Writer{}
	w.Int64(id)
	w.Uint64(rev)
	w.Uint64(mask)
	w.Raw(d.Marshal())
	return w.Finish()
}

func TestCompactWireParityAndZeroAlloc(t *testing.T) {
	sc := NewSyncedScalar(1.5, -2.25, 0, -42, -7, -9999999999, true, 3.14159, 12345)
	var _ registry.DirectCompactFlushEntity = sc

	// Test negative, zero, and full-mask values.
	sc.SetPosition3D(0, -3.5, 9.25)
	sc.SetHp(-1)
	sc.SetDeltaS(-12345)
	sc.SetBig(-1)
	sc.SetFlag(false)
	sc.SetScore(0)

	var slab []byte
	gotFlush, mask, err := sc.Golem_AppendCompactFlushUpdate(slab, nil)
	if err != nil || mask == 0 {
		t.Fatalf("flush err=%v mask=%b", err, mask)
	}
	want := canonicalCompactScalar(sc, mask)
	if !bytes.Equal(gotFlush, want) {
		t.Fatalf("Scalar flush bytes:\n got %x\nwant %x", gotFlush, want)
	}
	gotMask, err := sc.Golem_AppendCompactDeltaMask(nil, sc.PublicReplicationMask(mask))
	if err != nil {
		t.Fatal(err)
	}
	wantPub := canonicalCompactScalar(sc, sc.PublicReplicationMask(mask))
	if !bytes.Equal(gotMask, wantPub) {
		t.Fatalf("Scalar public compact bytes:\n got %x\nwant %x", gotMask, wantPub)
	}
	gotMarshal, err := sc.MarshalCompactDeltaMask(mask)
	if err != nil || !bytes.Equal(gotMarshal, want) {
		t.Fatalf("Scalar MarshalCompactDeltaMask mismatch: err=%v", err)
	}

	// Zero-alloc check for fixed scalar direct append.
	buf := make([]byte, 0, 256)
	if n := testing.AllocsPerRun(100, func() {
		buf, _ = sc.Golem_AppendCompactDeltaMask(buf[:0], mask)
	}); n != 0 {
		t.Fatalf("Scalar Golem_AppendCompactDeltaMask allocated %v times", n)
	}

	// Direct scalar with string and bytes (including empty values).
	tx := NewSyncedTexted(1, 2, 3, "hello", []byte{1, 2, 3}, 10, 77)
	tx.SetName("")
	tx.SetBlob(nil)
	tx.SetHp(-5)
	gotTx, txMask, err := tx.Golem_AppendCompactFlushUpdate(nil, nil)
	if err != nil || txMask == 0 {
		t.Fatalf("texted flush err=%v mask=%b", err, txMask)
	}
	if wantTx := canonicalCompactTexted(tx, txMask); !bytes.Equal(gotTx, wantTx) {
		t.Fatalf("Texted flush bytes:\n got %x\nwant %x", gotTx, wantTx)
	}
	if n := testing.AllocsPerRun(100, func() {
		buf, _ = tx.Golem_AppendCompactDeltaMask(buf[:0], txMask)
	}); n != 0 {
		t.Fatalf("Texted Golem_AppendCompactDeltaMask allocated %v times", n)
	}

	// Collection entity (list<string>).
	ls := NewSyncedListed(1, 2, 3, []string{"a", "b"}, 5, 88)
	ls.SetTags([]string{"x"})
	ls.SetHp(9)
	gotLs, lsMask, err := ls.Golem_AppendCompactFlushUpdate(nil, nil)
	if err != nil || lsMask == 0 {
		t.Fatalf("listed flush err=%v mask=%b", err, lsMask)
	}
	if wantLs := canonicalCompactListed(ls, lsMask); !bytes.Equal(gotLs, wantLs) {
		t.Fatalf("Listed flush bytes:\n got %x\nwant %x", gotLs, wantLs)
	}
}
`)
	runConsumer(t, dir, "go", "mod", "tidy")
	runConsumer(t, dir, "go", "test", "-count=1", "./generated")
}
