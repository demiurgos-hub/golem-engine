package partition_test

import (
	"path/filepath"
	"testing"

	client "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/client"
	flat "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	solid "github.com/demiurgos-hub/golem-engine/examples/partition/world3d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	c "github.com/demiurgos-hub/golem-engine/golem-go-client"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// Import an ordinary save, form a group, and restart from a running mesh.
// The restored owner-only state must reach the client after a fresh grant.
func TestSnapshotRestartPlayer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "world")
	old, rt := flat.NewServer(golem.ServerConfig{})
	check(t, old.CreateEntity(flat.NewSyncedWalker(-2, 0, 1, 77, leaderID)))
	check(t, old.CreateEntity(flat.NewSyncedWalker(-1, 0, 3, 88, followerID)))
	check(t, <-rt.SaveSnapshot(path))
	t.Run("capture", func(t *testing.T) {
		s := newRegions(t, golem.ServerConfig{})
		parent := flat.NewRuntime(s)
		for _, w := range s.Workers() {
			flat.NewWorkerRuntime(w)
		}
		check(t, parent.LoadSnapshot(path))
		check(t, s.Workers()[0].SetAuthorityGroup(leaderID, followerID))
		ctx := startGame(t, s)
		check(t, receive(t, ctx, parent.SaveSnapshotOnTick(path)))
	})
	s, opts, _ := splitTransport(t, c.TransportWebSocket)
	ws := s.Workers()
	parent := flat.NewRuntime(s)
	commands := make(chan golem.WorkerID, 2)
	for _, w := range ws {
		r := flat.NewWorkerRuntime(w)
		r.Commands.BindAllHandlers(func(_ *golem.Session, err error) { t.Error(err) })
		r.Commands.OnWalk(func(_ int64, e *flat.SyncedWalker, _ *flat.WalkCommand) {
			e.SetSteps(e.Steps() + 1)
			commands <- w.ID()
		})
	}
	check(t, parent.LoadSnapshot(path))
	if _, owned := ws[0].Owner(followerID); owned {
		t.Fatal("stale session granted")
	}
	ws[0].OnConnect(func(session *golem.Session) {
		if !ws[0].SetOwner(followerID, session.ID) {
			t.Error("grant failed")
		}
		if err := ws[0].AssignFOI(session.ID, followerID, 8, 0); err != nil {
			t.Error(err)
		}
	})
	ctx := startGame(t, s)
	conn, observer := connectObserver(t, ctx, opts)
	observer.follower(t, ctx, -1, 3, 88)
	check(t, client.SendWalkOrdered(conn, followerID, 1))
	if got := receive(t, ctx, commands); got != 0 {
		t.Fatal(got)
	}
	observer.follower(t, ctx, -1, 4, 88)
	check(t, teleport(t, ctx, ws[0], leaderID, golem.TeleportTarget{Position: p.Vec3{X: 1}}))
	check(t, client.SendWalkOrdered(conn, followerID, 1))
	if got := receive(t, ctx, commands); got != 1 {
		t.Fatal(got)
	}
	observer.follower(t, ctx, 2, 5, 88)
}

func TestSnapshotRestartXZ(t *testing.T) {
	path := filepath.Join(t.TempDir(), "world")
	s := newRegions(t, golem.ServerConfig{})
	for _, w := range s.Workers() {
		solid.NewWorkerRuntime(w)
	}
	for i, x := range []float32{-2, 2, 70} {
		check(t, s.Workers()[i].CreateEntity(solid.NewSyncedWalker(x, 300, float32(i*8-8), 42, 77, int64(i+1))))
	}
	check(t, <-solid.NewRuntime(s).SaveSnapshot(path))
	dst, err := golem.NewPartitionedServer(golem.ServerConfig{CellSize: 4, TickRate: 50}, golem.PartitionConfig{
		Bounds: golem.Bounds{Min: golem.Point{X: -30, Y: -20}, Max: golem.Point{X: 90, Y: 20}},
		Sites:  []golem.Point{{Y: 10}, {Y: -10}}, WorkerFOI: 12,
	})
	check(t, err)
	ws := dst.Workers()
	for _, w := range ws {
		solid.NewWorkerRuntime(w)
	}
	check(t, dst.LoadSnapshotStrict(path, solid.SchemaFingerprint, solid.RestoreEntity))
	for id, owner := range map[int64]int{1: 1, 2: 0, 3: 0} {
		e, ok := ws[owner].Get(id)
		if !ok {
			t.Fatalf("entity %d placed on wrong Worker", id)
		}
		walker := e.(*solid.SyncedWalker)
		_, y, _ := walker.Position3D()
		if walker.Server() != ws[owner].Server || walker.Secret() != 77 || y != 300 || walker.Steps() != 42 {
			t.Fatal("lost 3D state")
		}
	}
	ctx := startGame(t, dst)
	check(t, teleport(t, ctx, ws[1], 1, golem.TeleportTarget{Position: p.Vec3{X: -2, Y: 300, Z: 6}}))
	onWorker(t, ctx, ws[0], func() {
		e, ok := ws[0].Get(1)
		if !ok || e.(*solid.SyncedWalker).Server() != ws[0].Server {
			t.Error("3D handoff failed")
		}
	})
}
