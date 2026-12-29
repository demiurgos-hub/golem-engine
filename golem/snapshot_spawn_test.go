package golem

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

type snapshotSpawner struct {
	*meshEntity
	spawn func(*Worker, int64)
}

func (e *snapshotSpawner) OnSpawn() { e.spawn(e.srv.Worker(), e.id) }

func TestSnapshotSpawnIDs(t *testing.T) {
	path := saveStrictTestSnapshot(t, &meshEntity{walkingEntity: person(1, 0)}, &meshEntity{walkingEntity: person(2, 0)}, &meshEntity{walkingEntity: person(20, 0)}, &meshEntity{walkingEntity: person(99, 0)})
	for _, seed := range []int64{0, 41} {
		s := NewServer(ServerConfig{})
		s.SetEntityIDCounter(seed)
		last := max(seed, 20)
		spawn := func(w *Worker, id int64) {
			helper := &snapshotTestEntity{typeName: "helper"}
			if err := w.CreateEntity(helper); err != nil {
				t.Error(err)
			}
			last++
			if helper.id != last {
				t.Errorf("after %d got %d want %d", id, helper.id, last)
			}
		}
		err := s.LoadSnapshot(path, "strict-fingerprint", func(r snapshot.Record) (Entity, error) {
			if r.EntityID == 99 {
				return nil, errors.New("skipped")
			}
			return &snapshotSpawner{&meshEntity{walkingEntity: person(r.EntityID, 0)}, spawn}, nil
		})
		if err != nil || s.Len() != 6 || s.ReserveEntityID() != last+1 {
			t.Errorf("seed %d len %d last %d: %v", seed, s.Len(), last, err)
		}
	}
}

func TestPartitionRestoreSpawnGroups(t *testing.T) {
	data, err := snapshot.EncodePartition([]snapshot.Record{
		{EntityID: 1, TypeName: "e2e"}, {EntityID: 2, TypeName: "e2e"}, {EntityID: 3, TypeName: "e2e"},
	}, []snapshot.AuthorityLink{{Lead: 1, Member: 2}, {Lead: 1, Member: 3}}, "fp")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "world")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"merge", "member", "lead", "deleted", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			ws := testWorkers(t)
			a, b := ws[0], ws[1]
			spawn := func(w *Worker, id int64) {
				if id != 3 {
					return
				}
				helper := &meshEntity{walkingEntity: person(w.ReserveEntityID(), 5), transient: true}
				if err := w.CreateEntity(helper); err != nil {
					t.Fatal(err)
				}
				var err error
				switch mode {
				case "merge":
					err = w.SetAuthorityGroup(1, helper.id, 2)
				case "member":
					err = w.SetAuthorityGroup(helper.id, 2)
				case "lead":
					err = w.SetAuthorityGroup(helper.id, 1)
				default:
					w.DeleteEntity(2)
					if mode == "replaced" {
						err = w.CreateEntity(person(2, -100))
					}
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			err := a.gateway.root.LoadSnapshot(path, "fp", func(r snapshot.Record) (Entity, error) {
				return &snapshotSpawner{&meshEntity{walkingEntity: person(r.EntityID, -100)}, spawn}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			check := func(w *Worker, id, lead int64) {
				t.Helper()
				got, ok := w.AuthorityGroup(id)
				if ok != (lead != 0) || got != lead {
					t.Fatalf("%d: lead %d want %d", id, got, lead)
				}
			}
			switch mode {
			case "merge":
				check(a, 4, 1)
				check(a, 2, 1)
				if !a.footprint.published.Load().contains(4) {
					t.Fatal("missing outlier")
				}
				// Keep the entire assembly inside the world after landing.
				jump := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: -20}})
				acceptGroup(t, b)
				if err := <-jump; err != nil {
					t.Fatal(err)
				}
				for _, id := range []int64{2, 3, 4} {
					check(b, id, 1)
				}
			case "member":
				check(a, 2, 4)
				check(a, 3, 1)
			case "lead":
				check(a, 1, 4)
				check(a, 2, 0)
				check(a, 3, 0)
			default:
				check(a, 2, 0)
				check(a, 3, 1)
			}
		})
	}
}
