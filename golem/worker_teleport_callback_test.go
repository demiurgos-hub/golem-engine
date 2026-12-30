package golem

import (
	"errors"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func TestTeleportOnTickCommit(t *testing.T) {
	for _, reject := range []bool{false, true} {
		for mask := range 4 {
			ws := testWorkers(t)
			a, b := ws[0], ws[2]
			lead := &meshEntity{walkingEntity: person(1, -100)}
			if err := a.CreateEntity(lead); err != nil {
				t.Fatal(err)
			}
			if err := a.CreateEntity(&meshEntity{walkingEntity: person(2, -99)}); err != nil {
				t.Fatal(err)
			}
			if err := a.SetAuthorityGroup(1, 2); err != nil {
				t.Fatal(err)
			}
			denied := errors.New("denied")
			if reject {
				b.AdmitTransfer(func(int64, Point) error { return denied })
			}
			count := 0
			if err := a.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, e Entity, err error) {
				count++
				if e != lead || w.tick == 0 {
					t.Fatal("wrong entity or tick")
				}
				if reject {
					if w != a || !errors.Is(err, denied) {
						t.Fatal(w.ID(), err)
					}
					return
				}
				if w != b || err != nil {
					t.Fatal("source still held or wrong destination", err)
				}

				if _, ok := b.Get(2); !ok {
					t.Fatal("missing follower")
				}
				lead.private--
			}); err != nil {
				t.Fatal(err)
			}
			if count != 0 || b.arrivals.reserved.Load() != 1 {
				t.Fatal("committed outside tick")
			}
			snap := queueMeshCapture(a.gateway.root)
			if mask&1 != 0 {
				a.capturePendingSnapshot()
			}
			if mask&2 != 0 {
				b.capturePendingSnapshot()
			}
			a.publishDepartures()
			driveWorker(t, b)
			if mask == 1 || mask == 2 {
				if count != 0 || int(b.arrivals.reserved.Load()) != 1 || len(a.outgoing) != 2 {
					t.Fatal("crossed a partial capture")
				}
				driveWorker(t, a)
				driveWorker(t, b)
			}
			driveWorker(t, a)
			driveWorker(t, b)
			driveWorker(t, ws[1])
			got := <-snap
			records, _, err := snapshot.DecodePartition(got.data, "fp")
			if err != nil || got.err != nil || len(records) != 2 {
				t.Fatal(got.err, err)
			}
			for _, rec := range records {
				if rec.EntityID != 1 {
					continue
				}
				e, err := restoreMeshEntity(rec)
				if err != nil {
					t.Fatal(err)
				}
				m := e.(*meshEntity)
				if (m.x == 100) != (m.private == 776) || (m.x == 100) != (!reject && mask == 0) {
					t.Fatal("fare inconsistent", m)
				}
			}
			driveWorker(t, b)
			driveWorker(t, a)
			if count != 1 || a.teleportCount != 0 {
				t.Fatal(count)
			}
		}
	}
}

func TestTeleportOnTickDeletionAndLocal(t *testing.T) {
	for _, w := range []*Worker{NewServer(ServerConfig{}).Worker(), testWorkers(t)[0]} {
		w.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
		e := person(1, -100)
		if err := w.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		calls := 0
		jump := TeleportTarget{Position: p.Vec3{X: -101}}
		if err := w.TeleportOnTick(1, jump, func(dst *Worker, got Entity, err error) {
			calls++
			if dst != w || got != e || err != nil {
				t.Fatal(err)
			}
		}); err != nil {
			t.Fatal(err)
		}
		driveWorker(t, w)
		if err := w.TeleportOnTick(1, jump, func(dst *Worker, got Entity, err error) {
			calls++
			if dst != w || got != nil || !errors.Is(err, ErrAuthority) {
				t.Fatal("charged replacement", err)
			}
		}); err != nil {
			t.Fatal(err)
		}
		w.DeleteEntity(1)
		if err := w.CreateEntity(person(1, -100)); err != nil {
			t.Fatal(err)
		}
		driveWorker(t, w)
		if calls != 2 || w.teleportCount != 0 {
			t.Fatal(calls)
		}
	}
}

func TestTeleportCallbackImmediateReversal(t *testing.T) {
	ws := testWorkers(t)
	a, b := ws[0], ws[2]
	groupPeople(t, a, 1, 2)
	if err := a.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	var events string
	b.OnArrival(func(e Entity, _ WorkerID) {
		if e.EntityID() == 1 {
			if err := b.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: -94}}, func(w *Worker, e Entity, err error) {
				if err != nil || w != a || e == nil {
					t.Fatal(err)
				}
				events += "back"
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
	if err := a.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, e Entity, err error) {
		if err != nil || w != b || e == nil {
			t.Fatal(err)
		}
		events += "there"
	}); err != nil {
		t.Fatal(err)
	}
	a.publishDepartures()
	driveWorker(t, b)
	driveWorker(t, a)
	if events != "thereback" {
		t.Fatal(events)
	}
}
