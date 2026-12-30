package golem

import (
	"fmt"
	"slices"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// Two live WebTransport sessions share a group. The destination changes
// three times before a single command drain or visibility reconciliation.
func TestPartitionGroupAudienceAndCommands(t *testing.T) {
	cfg := threeRegions()
	cfg.Connect = func(*Session) WorkerID { return 0 }
	root, err := NewPartitionedServer(ServerConfig{
		Addr: freeUDPAddr(t), DevSelfSignedCert: true, CellSize: 8,
		StateUpdateLane: StateUpdateLaneDatagram,
	}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range root.Workers() {
		w.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) {
			return []byte(fmt.Sprintf("gone:%d:%d", id, rev)), nil
		})
	}
	startReplicationListener(t, root)
	a, b, c := root.Workers()[0], root.Workers()[1], root.Workers()[2]
	var sessions []int64
	for _, id := range []int64{1, 2} {
		_, _, sid := partitionPeer(t, a)
		sessions = append(sessions, sid)
		if err := a.SpawnAvatar(root.gateway.route(sid).session, person(id, -100+float64(id)), AvatarOptions{FOIRadius: 10}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.CreateEntity(person(3, -96)); err != nil {
		t.Fatal(err)
	}
	if err := a.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	check := func() {
		t.Helper()
		for _, id := range []int64{1, 2, 3} {
			requireAudience(t, root, id, sessions...)
		}
	}
	check()
	type sequence int
	got := map[int64][]sequence{}
	var move sequence
	send := func(id int64) {
		t.Helper()
		if err := SendWorkerCommand(b, WorkerEntityTarget(id), move); err != nil {
			t.Fatal(err)
		}
	}
	for _, w := range []*Worker{a, c} {
		RegisterEntityWorkerCommand(w, func(from WorkerID, e Entity, cmd sequence) (any, error) {
			if w != c || from != b.ID() {
				t.Fatal("delivery did not use the final owner's handler")
			}
			check()
			got[e.EntityID()] = append(got[e.EntityID()], cmd)
			return nil, nil
		})
		w.OnTransferSuspend(func(Entity, WorkerID) { check() })
		w.OnArrival(func(e Entity, _ WorkerID) {
			check()
			send(e.EntityID())
		})
	}
	send(1)
	send(2)
	src := a
	for _, dst := range []*Worker{c, a, c} {
		move++
		result := src.Teleport(1, TeleportTarget{Position: p.Vec3{X: float32(dst.Region().Site.X)}})
		acceptGroup(t, dst)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		check()
		src = dst
	}
	driveWorker(t, c)
	for _, id := range []int64{1, 2} {
		if !slices.Equal(got[id], []sequence{0, 1, 2, 3}) {
			t.Fatalf("member %d got %v", id, got[id])
		}
		requireAudience(t, root, id, sessions...)
	}
	requireAudience(t, root, 3)
	if stats := root.WorkerMessagingStats(); stats.Accepted != 8 || stats.Executed != 8 || stats.Forwarded != 12 {
		t.Fatalf("message accounting: %+v", stats)
	}
}
