package golem

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func restoreMeshEntity(r snapshot.Record) (Entity, error) {
	e := &meshEntity{walkingEntity: person(r.EntityID, 0)}
	_, err := fmt.Sscan(string(r.StateData), &e.x, &e.private)
	return e, err
}

func TestPartitionSnapshotRestoreLayout(t *testing.T) {
	src := testWorkers(t)[0]
	for i, x := range []float64{-52, -49, 110} {
		if err := src.CreateEntity(&meshEntity{walkingEntity: person(int64(i+1), x)}, 74); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "world")
	if err := <-src.gateway.root.SaveSnapshot("fp", path); err != nil {
		t.Fatal(err)
	}
	if err := NewServer(ServerConfig{}).LoadSnapshot(path, "fp", restoreMeshEntity); err == nil {
		t.Fatal("dropped group links")
	}
	for _, strict := range []bool{false, true} {
		for _, sites := range [][]Point{{{}}, {{0, 0}, {-100, 0}}, {{100, 0}, {0, 0}, {-100, 0}}} {
			cfg := threeRegions()
			cfg.Sites = sites
			dst, err := NewPartitionedServer(ServerConfig{CellSize: 8}, cfg)
			if err != nil {
				t.Fatal(err)
			}
			load := dst.LoadSnapshot
			spawned := 1
			if strict {
				load = dst.LoadSnapshotStrict
				spawned = 0
			}
			if err := load(path, "fp", restoreMeshEntity); err != nil {
				t.Fatal(err)
			}
			ws := dst.Workers()
			w := ws[len(ws)-1]
			if lead, ok := w.AuthorityGroup(2); !ok || lead != 1 {
				t.Fatal(lead, ok)
			}
			for _, id := range []int64{1, 2, 3} {
				owner := w
				if id == 3 {
					owner = ws[0]
				}
				e, ok := owner.Get(id)
				if !ok || owner.AuthorityGeneration(id) == 0 {
					t.Fatal("missing", id)
				}
				v := e.(*meshEntity)
				if v.spawned != spawned || v.srv != owner.Server || v.private != 777 {
					t.Fatal(v)
				}
				if _, ok := owner.Owner(id); ok {
					t.Fatal("restored a session")
				}
			}
			if dst.ReserveEntityID() != 4 {
				t.Fatal("counter")
			}
			if len(ws) > 1 {
				if !w.footprint.published.Load().contains(2) {
					t.Fatal("lost outlying member coverage")
				}
				done := w.Teleport(1, TeleportTarget{Position: p.Vec3{X: 90}})
				acceptGroup(t, ws[0])
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if lead, ok := ws[0].AuthorityGroup(2); !ok || lead != 1 {
					t.Fatal("lost group after transfer")
				}
			}
		}
	}
}

func TestPartitionStrictRollback(t *testing.T) {
	ws := testWorkers(t)
	s := ws[0].gateway.root
	b := &planarTestBackend{recordingBackend2D: newRecordingBackend2D()}
	ws[0].SetCollisionLayers(NewCollisionLayers().Bind(b).Define("door"))
	bad := &planarTestBackend{recordingBackend2D: newRecordingBackend2D()}
	ws[2].SetCollisionLayers(NewCollisionLayers().Bind(bad).Define("other"))
	path := saveStrictTestSnapshot(t, &meshEntity{walkingEntity: person(5, -95)}, &meshEntity{walkingEntity: person(9, 99)})
	restore := func(r snapshot.Record) (Entity, error) {
		if _, err := s.CaptureSnapshot("fp"); err == nil {
			t.Fatal("capture during restore")
		}
		e, err := restoreMeshEntity(r)
		return &planarFixture{walkingEntity: e.(*meshEntity).walkingEntity}, err
	}
	if err := s.LoadSnapshotStrict(path, "strict-fingerprint", restore); err == nil {
		t.Fatal("unbound layer accepted")
	}
	if len(b.added) != 0 || len(b.removed) != 1 || s.ReserveEntityID() != 1 {
		t.Fatal("rollback", b.added, b.removed)
	}
	for _, w := range ws {
		if w.Len() != 0 || w.AuthorityGeneration(5) != 0 || w.AuthorityGeneration(9) != 0 {
			t.Fatal("authority leaked")
		}
		flush, err := w.reg.FlushAll()
		if err != nil || len(flush.Spawns)+len(flush.Removals) != 0 {
			t.Fatal(flush, err)
		}
	}
	ws[2].SetCollisionLayers(NewCollisionLayers().Bind(bad).Define("door"))
	if err := s.LoadSnapshotStrict(path, "strict-fingerprint", restore); err != nil || len(b.added) != 1 || len(bad.added) != 1 {
		t.Fatal(err)
	}
	if err := s.LoadSnapshotStrict(path, "strict-fingerprint", restore); err == nil {
		t.Fatal("duplicate id accepted")
	}
}

type meshSpawnReplace struct{ *meshEntity }

func (e *meshSpawnReplace) OnSpawn() {
	s := e.srv
	s.DeleteEntity(e.id)
	if err := s.CreateEntity(person(e.id, e.x)); err != nil {
		panic(err)
	}
}

func TestPartitionRestoreSkippedAndReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "group")
	data, err := snapshot.EncodePartition([]snapshot.Record{
		{EntityID: 1, TypeName: "e2e", StateData: []byte("-100 1")},
		{EntityID: 2, TypeName: "e2e", StateData: []byte("100 2")},
	}, []snapshot.AuthorityLink{{Lead: 1, Member: 2}}, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	missing := errors.New("unknown type")
	for _, skip := range []bool{false, true} {
		ws := testWorkers(t)
		s := ws[0].gateway.root
		restore := func(r snapshot.Record) (Entity, error) {
			e, err := restoreMeshEntity(r)
			if r.EntityID == 1 {
				if skip {
					return nil, missing
				}
				return &meshSpawnReplace{e.(*meshEntity)}, nil
			}
			return e, err
		}
		if skip {
			if err := s.LoadSnapshotStrict(path, "fp", restore); !errors.Is(err, missing) {
				t.Fatal(err)
			}
		}
		if err := s.LoadSnapshot(path, "fp", restore); err != nil {
			t.Fatal(err)
		}
		if len(ws[0].groups) != 0 {
			t.Fatal("linked unrelated replacement")
		}
		if skip && ws[2].Len() != 1 {
			t.Fatal("follower lost without lead")
		}
	}
}

func TestPartitionRestoreRejectsInvalidPosition(t *testing.T) {
	s := testWorkers(t)[0].gateway.root
	for _, x := range []float64{151, -151} {
		path := saveStrictTestSnapshot(t, &meshEntity{walkingEntity: person(1, x)})
		if err := s.LoadSnapshotStrict(path, "strict-fingerprint", restoreMeshEntity); err == nil {
			t.Fatal("outside bounds")
		}
	}
}
