package golem

import (
	"errors"
	"slices"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func contactHandoff(t *testing.T, src, dst *Worker, id int64, x float32) error {
	t.Helper()
	done := src.Teleport(id, TeleportTarget{Position: p.Vec3{X: x}})
	if src != dst {
		select {
		case err := <-done:
			return err
		case h := <-dst.transfers:
			dst.pending[h] = true
			dst.acceptPending()
		default:
			t.Fatal("no offer")
		}
	}
	select {
	case err := <-done:
		return err
	default:
		t.Fatal("unfinished handoff")
		return nil
	}
}

func contactActor(t *testing.T, w *Worker, id int64, x float32) *navAgentEntity {
	t.Helper()
	e := &navAgentEntity{stubEntity: stubEntity{id: id}, x: x}
	if err := w.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	return e
}

func expectContactCounts(t *testing.T, e *navAgentEntity, enter, stay, exit int) {
	t.Helper()
	want := [3]int{enter, stay, exit}
	triggers := [3]int{len(e.triggerEnters), len(e.triggerStays), len(e.triggerExits)}
	solids := [3]int{len(e.collisionEnters), len(e.collisionStays), len(e.collisionExits)}
	if triggers != want || solids != want {
		t.Fatalf("entity %d: trigger %v, solid %v, want [enter stay exit] %v", e.id, triggers, solids, want)
	}
}

func contactBoth(a, b int64) []CollisionContact {
	return []CollisionContact{{A: a, B: b}, {A: b, B: a, Depth: 2, Normal: CollisionVec2{Y: 1}}}
}

func TestWorkerContactsGroupAndReversal(t *testing.T) {
	ws := testWorkers(t)
	src, dst, far := ws[0], ws[1], ws[2]
	for _, w := range ws {
		w.EnableContactEvents()
	}
	lead := contactActor(t, src, 2, -51)
	member := contactActor(t, src, 3, -52)
	stationary := contactActor(t, src, 1, -51)
	if err := src.SetAuthorityGroup(2, 3); err != nil {
		t.Fatal(err)
	}
	internal := contactBoth(2, 3)
	external := contactBoth(1, 3)
	both := slices.Concat(internal, external)
	src.dispatchContactEvents(both)
	// Reject after the lead's admission and verify the whole group stays.
	blocked := errors.New("blocked")
	dst.AdmitTransfer(func(id int64, _ Point) error {
		if id == 3 {
			return blocked
		}
		return nil
	})
	if err := contactHandoff(t, src, dst, 2, -49); !errors.Is(err, blocked) {
		t.Fatal(err)
	}
	src.dispatchContactEvents(both)
	dst.AdmitTransfer(nil)
	// An ordinary crossing publishes both shapes and the stationary partner.
	lead.SetPosition(-49, 0)
	if err := src.publish(); err != nil {
		t.Fatal(err)
	}
	if err := dst.receiveReplicas(); err != nil {
		t.Fatal(err)
	}
	// A contact between two replicas cannot seed a stay for either one.
	dst.dispatchContactEvents(both)
	if len(dst.triggerPairs)+len(dst.solidPairs) != 0 {
		t.Fatal("recorded replica-only contacts")
	}
	acceptAudienceMove(t, dst)
	src.dispatchContactEvents(external)
	dst.dispatchContactEvents(both)
	expectContactCounts(t, lead, 1, 2, 0)
	expectContactCounts(t, member, 2, 4, 0)
	expectContactCounts(t, stationary, 1, 2, 0)
	if got := stationary.collisionStays[1]; got.other == nil || got.other.EntityID() != 3 || got.other == member || got.normal.Y != -1 {
		t.Fatalf("wrong stationary contact: %+v", got)
	}
	// Reverse twice without stepping, then jump to a non-neighbour. The
	// internal overlap continues while the external one ends on both sides.
	for _, move := range []struct {
		from, to *Worker
		x        float32
	}{{dst, src, -51}, {src, dst, -49}, {dst, far, 95}} {
		if err := contactHandoff(t, move.from, move.to, 2, move.x); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		for _, w := range ws {
			if err := w.receiveReplicas(); err != nil {
				t.Fatal(err)
			}
		}
		src.dispatchContactEvents(nil)
		dst.dispatchContactEvents(nil)
		far.dispatchContactEvents(internal)
	}
	expectContactCounts(t, lead, 1, 4, 0)
	expectContactCounts(t, member, 2, 6, 1)
	expectContactCounts(t, stationary, 1, 2, 1)
	if member.triggerExits[0] != nil || stationary.collisionExits[0] != nil {
		t.Fatal("retained a remote entity beyond projection range")
	}
}

func TestWorkerContactsIndependentReceiverHistory(t *testing.T) {
	ws := testWorkers(t)
	a, b := ws[0], ws[1]
	a.EnableContactEvents()
	b.EnableContactEvents()
	x, y := contactActor(t, a, 1, -51), contactActor(t, b, 2, -49)
	if err := b.publish(); err != nil {
		t.Fatal(err)
	}
	if err := a.receiveReplicas(); err != nil {
		t.Fatal(err)
	}
	// Only x has seen this overlap before the two become co-located.
	a.dispatchContactEvents(contactBoth(1, 2))
	if err := contactHandoff(t, a, b, 1, -49); err != nil {
		t.Fatal(err)
	}
	b.dispatchContactEvents(contactBoth(2, 1))
	expectContactCounts(t, x, 1, 1, 0)
	expectContactCounts(t, y, 1, 0, 0)
	if x.collisionStays[0].normal.Y != 1 || y.collisionEnters[0].normal.Y != -1 {
		t.Fatal("lost receiver-relative normals")
	}
	if err := contactHandoff(t, b, b, 1, 10); err != nil {
		t.Fatal(err)
	}
	b.dispatchContactEvents(nil)
	b.dispatchContactEvents(nil)
	expectContactCounts(t, x, 1, 1, 1)
	expectContactCounts(t, y, 1, 0, 1)
}

func TestWorkerContactsReuse(t *testing.T) {
	for _, partitioned := range []bool{false, true} {
		w := NewServer(ServerConfig{}).Worker()
		if partitioned {
			w = testWorkers(t)[1]
		}
		w.EnableContactEvents()
		x, old := contactActor(t, w, 1, 0), contactActor(t, w, 2, 0)
		w.dispatchContactEvents(contactBoth(1, 2))
		w.DeleteEntity(2)
		replacement := contactActor(t, w, 2, 0)
		w.dispatchContactEvents(contactBoth(1, 2))
		expectContactCounts(t, old, 1, 0, 0)
		expectContactCounts(t, replacement, 1, 0, 0)
		expectContactCounts(t, x, 2, 0, 1)
		if x.triggerExits[0] != nil || x.collisionExits[0] != nil || x.triggerEnters[1] != replacement {
			t.Fatal("replaced ID received stale contact")
		}
		w.OnContact(func([]CollisionContact) {
			w.DeleteEntity(2)
			replacement = contactActor(t, w, 2, 0)
		})
		w.dispatchContactEvents(contactBoth(1, 2))
		w.dispatchContactEvents(nil)
		expectContactCounts(t, replacement, 0, 0, 0)
		if x.triggerExits[1] != nil {
			t.Fatal("raw callback changed the identity of a sampled contact")
		}
	}
}
