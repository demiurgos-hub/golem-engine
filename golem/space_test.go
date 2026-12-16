package golem

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func entitySpaceOf(t *testing.T, s *Server, id int64) SpaceID {
	t.Helper()
	space, ok := s.EntitySpace(id)
	if !ok {
		t.Fatalf("entity %d has no space", id)
	}
	return space
}

func TestCreateEntityInAndEntitySpace(t *testing.T) {
	s := NewServer(ServerConfig{})
	plain := &snapshotTestEntity{typeName: "Monster"}
	if err := s.CreateEntity(plain); err != nil {
		t.Fatal(err)
	}
	var spawnSpace SpaceID
	spaced := &setupTestEntity{snapshotTestEntity: snapshotTestEntity{typeName: "Monster"}}
	spaced.spawn = func() { spawnSpace, _ = s.EntitySpace(spaced.id) }
	if err := s.CreateEntityIn(3, spaced, 11); err != nil {
		t.Fatal(err)
	}
	if entitySpaceOf(t, s, plain.id) != 0 || entitySpaceOf(t, s, spaced.id) != 3 || spawnSpace != 3 {
		t.Fatalf("spaces: plain %d, spaced %d, in OnSpawn %d", entitySpaceOf(t, s, plain.id), entitySpaceOf(t, s, spaced.id), spawnSpace)
	}
	if owner, ok := s.Owner(spaced.id); !ok || owner != 11 {
		t.Fatal("CreateEntityIn lost the owner")
	}
	if err := s.CreateEntityIn(4, &snapshotTestEntity{typeName: "Monster"}, 1, 2); err == nil {
		t.Fatal("CreateEntityIn accepted two owners")
	}
	if _, ok := s.EntitySpace(999); ok {
		t.Fatal("unknown entity resolved a space")
	}
	s.DeleteEntity(spaced.id)
	if s.reg.SpacesInUse() {
		t.Fatal("deleted entity kept its space")
	}
}

func TestCreateEntityWithSetupInResolvesProvisionalSpace(t *testing.T) {
	s := NewServer(ServerConfig{})
	e := &snapshotTestEntity{typeName: "Monster"}
	var setupSpace SpaceID
	var moveErr error
	err := s.CreateEntityWithSetupIn(5, e, func(Entity) (func() error, error) {
		setupSpace, _ = s.EntitySpace(e.id)
		moveErr = s.SetEntitySpace(e.id, 6)
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if setupSpace != 5 || entitySpaceOf(t, s, e.id) != 5 {
		t.Fatalf("setup space %d, published space %d", setupSpace, entitySpaceOf(t, s, e.id))
	}
	if moveErr == nil {
		t.Fatal("SetEntitySpace moved a provisional entity")
	}

	failed := &snapshotTestEntity{typeName: "Monster"}
	failure := errors.New("setup failed")
	if err := s.CreateEntityWithSetupIn(7, failed, func(Entity) (func() error, error) { return nil, failure }); !errors.Is(err, failure) {
		t.Fatalf("setup error = %v", err)
	}
	if _, ok := s.EntitySpace(failed.id); ok {
		t.Fatal("failed setup left a space")
	}
	s.DeleteEntity(e.id)
	if s.reg.SpacesInUse() {
		t.Fatal("space entries leaked")
	}
}

func TestSpawnAvatarInSpace(t *testing.T) {
	s := NewServer(ServerConfig{})
	e := &avatarEntity{}
	if err := s.SpawnAvatar(&Session{ID: 4}, e, AvatarOptions{Space: 9}); err != nil {
		t.Fatal(err)
	}
	if entitySpaceOf(t, s, e.id) != 9 {
		t.Fatal("avatar not created in AvatarOptions.Space")
	}
	other := &avatarEntity{}
	if err := s.SpawnAvatar(&Session{ID: 5}, other, AvatarOptions{}); err != nil {
		t.Fatal(err)
	}
	if entitySpaceOf(t, s, other.id) != 0 {
		t.Fatal("default avatar not in space 0")
	}
}

func TestSetEntitySpaceGuards(t *testing.T) {
	s := NewServer(ServerConfig{})
	e := &snapshotTestEntity{typeName: "Monster"}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEntitySpace(999, 1); err == nil {
		t.Fatal("unknown entity moved")
	}
	if err := s.SetEntitySpace(e.id, 2); err != nil || entitySpaceOf(t, s, e.id) != 2 {
		t.Fatalf("move: %v", err)
	}
	if err := s.SetEntitySpace(e.id, 2); err != nil {
		t.Fatalf("same-space move: %v", err)
	}
	s.life = lifecycleStopped
	if err := s.SetEntitySpace(e.id, 3); !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("stopped server move = %v", err)
	}
}

func TestSetEntitySpaceRejectsPhysicsAndNavigation(t *testing.T) {
	s := NewServer(ServerConfig{})
	w := &physicsTestWorld{}
	if err := s.SetPhysicsWorld(w); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSurfaceNavigation(&navigationTestBackend{revision: 1}, NavigationConfig{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 2, 3} {
		if err := s.CreateEntity(&navigationTestEntity{id: id}); err != nil {
			t.Fatal(err)
		}
	}
	physicsTestAttach(t, s, w, 1, p.FreeDynamic, PhysicsAttachmentConfig{})
	if err := s.AttachNavigation(2, NavigationAgentConfig{Profile: "human", Speed: 2, Projection: surface.ProjectionOptions{Horizontal: 1, Up: 1, Down: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEntitySpace(1, 4); err == nil || !strings.Contains(err.Error(), "physics") {
		t.Fatalf("physics-attached move = %v", err)
	}
	if err := s.SetEntitySpace(2, 4); err == nil || !strings.Contains(err.Error(), "navigation") {
		t.Fatalf("navigation-attached move = %v", err)
	}
	if entitySpaceOf(t, s, 1) != 0 || entitySpaceOf(t, s, 2) != 0 {
		t.Fatal("rejected move changed a space")
	}
	if err := s.SetEntitySpace(3, 4); err != nil {
		t.Fatalf("plain entity move beside physics: %v", err)
	}
	s.physics.stepping = true
	err := s.SetEntitySpace(3, 5)
	s.physics.stepping = false
	if !errors.Is(err, p.ErrBusy) {
		t.Fatalf("move while stepping = %v", err)
	}
}

func TestReplicationFrameMoved(t *testing.T) {
	for _, mode := range []struct {
		name     string
		cellSize float64
		tick     func(*Server) error
	}{
		{"broadcast", 0, (*Server).runBroadcastTick},
		{"interest", 4, (*Server).runInterestTick},
	} {
		t.Run(mode.name, func(t *testing.T) {
			srv := newObserverTestServer(t, mode.cellSize)
			for id := int64(1); id <= 3; id++ {
				if err := srv.CreateEntity(&interestTickEntity{id: id, full: []byte{byte(id)}}); err != nil {
					t.Fatal(err)
				}
			}
			var moved [][]EntitySpaceMove
			defer srv.ObserveReplication(func(f ReplicationFrame) {
				moved = append(moved, append([]EntitySpaceMove(nil), f.Moved...))
			})()
			step := func() {
				t.Helper()
				srv.tick++
				if err := mode.tick(srv); err != nil {
					t.Fatal(err)
				}
			}
			step()
			for _, move := range []struct {
				id    int64
				space SpaceID
			}{{2, 4}, {1, 3}, {2, 5}, {3, 6}, {3, 0}} {
				if err := srv.SetEntitySpace(move.id, move.space); err != nil {
					t.Fatal(err)
				}
			}
			step()
			step()
			if err := srv.SetEntitySpace(1, 0); err != nil {
				t.Fatal(err)
			}
			step()
			want := [][]EntitySpaceMove{
				nil,
				{{ID: 2, From: 0, To: 5}, {ID: 1, From: 0, To: 3}},
				nil,
				{{ID: 1, From: 3, To: 0}},
			}
			if !reflect.DeepEqual(moved, want) {
				t.Fatalf("moved = %v, want %v", moved, want)
			}
		})
	}
}

func spacedSnapshotServer(t *testing.T) *Server {
	t.Helper()
	s := NewServer(ServerConfig{})
	if err := s.CreateEntity(&snapshotTestEntity{id: 4, typeName: "Monster", state: []byte{1}}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateEntityIn(7, &snapshotTestEntity{id: 9, typeName: "Monster", state: []byte{2}}); err != nil {
		t.Fatal(err)
	}
	return s
}

func restoreSnapshotTestEntity(rec snapshot.Record) (Entity, error) {
	return &snapshotTestEntity{id: rec.EntityID, typeName: rec.TypeName, state: rec.StateData}, nil
}

func snapshotFileVersion(t *testing.T, path string) byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data[4]
}

func TestSaveSnapshotKeepsVersion1WithoutSpaces(t *testing.T) {
	s := NewServer(ServerConfig{})
	if err := s.CreateEntity(&snapshotTestEntity{id: 4, typeName: "Monster", state: []byte{1}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "world.snap")
	if err := <-s.SaveSnapshot("fp", path); err != nil {
		t.Fatal(err)
	}
	if v := snapshotFileVersion(t, path); v != 1 {
		t.Fatalf("space-0 snapshot version = %d, want 1", v)
	}
}

func TestLoadSnapshotRestoresSpaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "world.snap")
	if err := <-spacedSnapshotServer(t).SaveSnapshot("fp", path); err != nil {
		t.Fatal(err)
	}
	if v := snapshotFileVersion(t, path); v != 2 {
		t.Fatalf("spaced snapshot version = %d, want 2", v)
	}
	r := NewServer(ServerConfig{})
	if err := r.LoadSnapshot(path, "fp", restoreSnapshotTestEntity); err != nil {
		t.Fatal(err)
	}
	if entitySpaceOf(t, r, 4) != 0 || entitySpaceOf(t, r, 9) != 7 {
		t.Fatal("LoadSnapshot did not restore spaces")
	}
}

// TestSaveSnapshotCapturesSpaceAndStateTogether holds the background write
// until after the entity moves and changes state, proving the saved record's
// space and state both come from the SaveSnapshot call. Another entity then
// overwrites the buffer its FullUpdate returned: the capture owns its bytes
// once SaveSnapshot returns.
func TestSaveSnapshotCapturesSpaceAndStateTogether(t *testing.T) {
	release := make(chan struct{})
	prev := writeSnapshotAsync
	writeSnapshotAsync = func(path string, data []byte) <-chan error {
		errc := make(chan error, 1)
		go func() {
			<-release
			errc <- <-snapshot.WriteAsync(path, data)
		}()
		return errc
	}
	t.Cleanup(func() { writeSnapshotAsync = prev })

	s := spacedSnapshotServer(t)
	moved, _ := s.Get(9)
	path := filepath.Join(t.TempDir(), "world.snap")
	done := s.SaveSnapshot("fp", path)
	if err := s.MoveToSpace(SpaceTransfer{To: 3, Entities: []int64{9}}); err != nil {
		t.Fatal(err)
	}
	moved.(*snapshotTestEntity).state = []byte{8}
	reused, _ := s.Get(4)
	reused.(*snapshotTestEntity).state[0] = 99
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	records, err := snapshot.Decode(data, "fp")
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range records {
		if rec.EntityID == 9 && (rec.Space != 7 || !bytes.Equal(rec.StateData, []byte{2})) {
			t.Fatalf("saved entity 9 = space %d state %v, want space 7 state [2]", rec.Space, rec.StateData)
		}
		if rec.EntityID == 4 && !bytes.Equal(rec.StateData, []byte{1}) {
			t.Fatalf("saved entity 4 state = %v, want [1]: the save read a buffer after SaveSnapshot returned", rec.StateData)
		}
	}
	if len(records) != 2 {
		t.Fatalf("saved %d records, want 2", len(records))
	}
}

// TestSaveSnapshotOnTickCapturesOneTick moves an entity between spaces 0 and 5
// on alternating ticks, setting its state to the space it enters, while another
// goroutine requests saves; every saved record must pair space and state.
func TestSaveSnapshotOnTickCapturesOneTick(t *testing.T) {
	s := NewServer(ServerConfig{TickRate: 200})
	e := &snapshotTestEntity{id: 9, typeName: "Monster", state: []byte{0}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.OnTick(func(float64, *Server) {
		to := SpaceID(5)
		if e.state[0] == 5 {
			to = 0
		}
		if err := s.MoveToSpace(SpaceTransfer{To: to, Entities: []int64{9}}); err != nil {
			// Teardown can cancel the server after the last tick has begun.
			if ctx.Err() == nil || !errors.Is(err, ErrServerNotRunning) {
				t.Error(err)
			}
			return
		}
		e.state = []byte{byte(to)}
	})
	ticked := make(chan struct{}, 1)
	s.OnTickEnd(func(uint64, time.Duration) {
		select {
		case ticked <- struct{}{}:
		default:
		}
	})
	runDone := make(chan error, 1)
	go func() { runDone <- s.Run(ctx) }()
	defer func() { cancel(); <-runDone }()
	<-ticked

	dir := t.TempDir()
	for i := 0; i < 20; i++ {
		path := filepath.Join(dir, fmt.Sprintf("tick-%d.snap", i))
		if err := <-s.SaveSnapshotOnTick("fp", path); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		records, err := snapshot.Decode(data, "fp")
		if err != nil || len(records) != 1 {
			t.Fatalf("decode: %d records, %v", len(records), err)
		}
		rec := records[0]
		if len(rec.StateData) != 1 || SpaceID(rec.StateData[0]) != rec.Space {
			t.Fatalf("save %d recorded space %d with state %v", i, rec.Space, rec.StateData)
		}
	}
}

// TestSaveSnapshotOnTickPendingAtShutdownFails queues a request after the
// tick's drain point and stops the server before the next tick.
func TestSaveSnapshotOnTickPendingAtShutdownFails(t *testing.T) {
	s := NewServer(ServerConfig{TickRate: 4})
	if err := s.CreateEntity(&snapshotTestEntity{id: 4, typeName: "Monster", state: []byte{1}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pending.snap")
	ctx, cancel := context.WithCancel(context.Background())
	requested := make(chan (<-chan error), 1)
	var once sync.Once
	s.OnTickEnd(func(uint64, time.Duration) {
		once.Do(func() {
			// Drained requests were captured before OnTickEnd; this one waits
			// for the next tick, which cancellation pre-empts.
			requested <- s.SaveSnapshotOnTick("fp", path)
			cancel()
		})
	})
	if err := s.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
	if err := <-<-requested; !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("pending request: %v, want ErrServerNotRunning", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed request wrote a snapshot: %v", err)
	}
}

func TestSaveSnapshotOnTickBeforeRunAndAfterStop(t *testing.T) {
	s := spacedSnapshotServer(t)
	path := filepath.Join(t.TempDir(), "world.snap")
	if err := <-s.SaveSnapshotOnTick("fp", path); err != nil {
		t.Fatalf("before Run: %v", err)
	}
	if v := snapshotFileVersion(t, path); v != 2 {
		t.Fatalf("before-Run snapshot version = %d, want 2", v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = s.Run(ctx)
	select {
	case err := <-s.SaveSnapshotOnTick("fp", path+".late"):
		if !errors.Is(err, ErrServerNotRunning) {
			t.Fatalf("after stop: %v, want ErrServerNotRunning", err)
		}
	default:
		t.Fatal("request after stop did not fail immediately")
	}
}

// decodeSnapshotRecords decodes captured snapshot bytes with fingerprint "fp",
// sorted by entity ID: captures list entities in registry map order.
func decodeSnapshotRecords(t *testing.T, data []byte) []snapshot.Record {
	t.Helper()
	records, err := snapshot.Decode(data, "fp")
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(records, func(a, b snapshot.Record) int { return cmp.Compare(a.EntityID, b.EntityID) })
	return records
}

// TestCaptureSnapshotOnTickMatchesSaveAndLoads checks that the captured bytes
// hold the records SaveSnapshot writes, in the same format version, and that
// writing them with snapshot.WriteAsync gives a file LoadSnapshot restores.
func TestCaptureSnapshotOnTickMatchesSaveAndLoads(t *testing.T) {
	s := spacedSnapshotServer(t)
	data, err := s.CaptureSnapshotOnTick(context.Background(), "fp")
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "saved.snap")
	if err := <-s.SaveSnapshot("fp", saved); err != nil {
		t.Fatal(err)
	}
	savedData, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	if data[4] != 2 || savedData[4] != data[4] {
		t.Fatalf("captured version %d, saved version %d, want 2", data[4], savedData[4])
	}
	if got, want := decodeSnapshotRecords(t, data), decodeSnapshotRecords(t, savedData); !reflect.DeepEqual(got, want) {
		t.Fatalf("captured records %+v, saved records %+v", got, want)
	}

	written := filepath.Join(t.TempDir(), "written.snap")
	if err := <-snapshot.WriteAsync(written, data); err != nil {
		t.Fatal(err)
	}
	r := NewServer(ServerConfig{})
	if err := r.LoadSnapshot(written, "fp", restoreSnapshotTestEntity); err != nil {
		t.Fatal(err)
	}
	if r.Len() != 2 || entitySpaceOf(t, r, 9) != 7 {
		t.Fatalf("restored %d entities, entity 9 in space %d", r.Len(), entitySpaceOf(t, r, 9))
	}
}

// TestCaptureSnapshotOnTickCapturesOneTick is
// TestSaveSnapshotOnTickCapturesOneTick for captured bytes: every record pairs
// the space and the state of one tick.
func TestCaptureSnapshotOnTickCapturesOneTick(t *testing.T) {
	s := NewServer(ServerConfig{TickRate: 200})
	e := &snapshotTestEntity{id: 9, typeName: "Monster", state: []byte{0}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	s.OnTick(func(float64, *Server) {
		to := SpaceID(5)
		if e.state[0] == 5 {
			to = 0
		}
		if err := s.MoveToSpace(SpaceTransfer{To: to, Entities: []int64{9}}); err != nil {
			t.Error(err)
		}
		e.state = []byte{byte(to)}
	})
	ticked := make(chan struct{})
	var tickOnce sync.Once
	s.OnTickEnd(func(uint64, time.Duration) { tickOnce.Do(func() { close(ticked) }) })
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- s.Run(ctx) }()
	defer func() { cancel(); <-runDone }()
	<-ticked // capture while running, not before Run
	for i := 0; i < 20; i++ {
		data, err := s.CaptureSnapshotOnTick(ctx, "fp")
		if err != nil {
			t.Fatal(err)
		}
		records := decodeSnapshotRecords(t, data)
		if len(records) != 1 || len(records[0].StateData) != 1 || SpaceID(records[0].StateData[0]) != records[0].Space {
			t.Fatalf("capture %d: %+v", i, records)
		}
	}
}

// TestCaptureSnapshotOnTickLifecycle covers a cancelled context, a request
// still queued when the tick loop stops, and a capture after Run returned,
// which is how a shutdown hook captures the final state.
func TestCaptureSnapshotOnTickLifecycle(t *testing.T) {
	s := NewServer(ServerConfig{TickRate: 4})
	e := &snapshotTestEntity{id: 4, typeName: "Monster", state: []byte{1}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := s.CaptureSnapshotOnTick(cancelled, "fp"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: %v, want context.Canceled", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	pending := make(chan error, 1)
	var once sync.Once
	s.OnTickEnd(func(uint64, time.Duration) {
		once.Do(func() {
			// Queued after this tick's drain; cancellation pre-empts the next.
			queued := make(chan struct{})
			go func() {
				_, err := s.CaptureSnapshotOnTick(context.Background(), "fp")
				pending <- err
			}()
			go func() {
				for {
					s.lifeMu.Lock()
					n := len(s.snapshotRequests)
					s.lifeMu.Unlock()
					if n > 0 {
						close(queued)
						return
					}
					time.Sleep(time.Millisecond)
				}
			}()
			<-queued
			cancel()
		})
	})
	if err := s.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
	if err := <-pending; !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("pending capture: %v, want ErrServerNotRunning", err)
	}

	if _, err := s.CaptureSnapshotOnTick(context.Background(), "fp"); !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("CaptureSnapshotOnTick after Run returned: %v, want ErrServerNotRunning", err)
	}
	e.state = []byte{3}
	data, err := s.CaptureSnapshot("fp")
	if err != nil {
		t.Fatalf("CaptureSnapshot after Run returned: %v", err)
	}
	if records := decodeSnapshotRecords(t, data); len(records) != 1 || !bytes.Equal(records[0].StateData, []byte{3}) {
		t.Fatalf("CaptureSnapshot after Run returned: %+v", records)
	}
}

// TestCaptureSnapshotInsideTickKeepsFileUntilWritten captures the snapshot
// and reads other state in one Post callback, as a two-step checkpoint does,
// and checks that the snapshot file keeps its previous content until the
// game writes the captured bytes.
func TestCaptureSnapshotInsideTickKeepsFileUntilWritten(t *testing.T) {
	s := NewServer(ServerConfig{TickRate: 200, ReuseSnapshotRecords: true})
	e := &snapshotTestEntity{id: 4, typeName: "Monster", state: []byte{1}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "world.snap")
	if err := <-s.SaveSnapshot("fp", path); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ticked := make(chan struct{})
	var tickOnce sync.Once
	s.OnTickEnd(func(uint64, time.Duration) { tickOnce.Do(func() { close(ticked) }) })
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- s.Run(ctx) }()
	defer func() { cancel(); <-runDone }()
	<-ticked

	type checkpoint struct {
		data  []byte
		other byte
		err   error
	}
	done := make(chan checkpoint, 1)
	if err := s.Post(func(*Server) {
		e.state = []byte{2}
		data, err := s.CaptureSnapshot("fp")
		// State kept outside the snapshot, read in the same tick.
		done <- checkpoint{data, e.state[0], err}
	}); err != nil {
		t.Fatal(err)
	}
	var cp checkpoint
	select {
	case cp = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("CaptureSnapshot inside Post did not return")
	}
	if cp.err != nil {
		t.Fatal(cp.err)
	}
	if records := decodeSnapshotRecords(t, cp.data); len(records) != 1 || records[0].StateData[0] != cp.other {
		t.Fatalf("captured %+v with other state %d", records, cp.other)
	}
	if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, before) {
		t.Fatalf("snapshot file changed before the game wrote it: %v", err)
	}
	if err := <-snapshot.WriteAsync(path, cp.data); err != nil {
		t.Fatal(err)
	}
	r := NewServer(ServerConfig{})
	if err := r.LoadSnapshot(path, "fp", restoreSnapshotTestEntity); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Get(4); !bytes.Equal(got.(*snapshotTestEntity).state, []byte{2}) {
		t.Fatalf("restored state %v, want [2]", got.(*snapshotTestEntity).state)
	}
}

// revisionedSnapshotTestEntity is snapshotTestEntity with a state revision
// and a FullUpdate counter, so record reuse can be observed.
type revisionedSnapshotTestEntity struct {
	snapshotTestEntity
	revision uint64
	encoded  int
}

func (e *revisionedSnapshotTestEntity) StateRevision() uint64        { return e.revision }
func (e *revisionedSnapshotTestEntity) ReusableSnapshotRecord() bool { return true }
func (e *revisionedSnapshotTestEntity) FullUpdate() ([]byte, error) {
	e.encoded++
	return append([]byte{byte(e.revision)}, e.state...), nil
}

// TestReuseSnapshotRecordsAfterReregistration deletes an entity, gives the
// detached object other state at the same revision and registers the same
// pointer again under the same ID: the next capture must hold the new state.
func TestReuseSnapshotRecordsAfterReregistration(t *testing.T) {
	s := NewServer(ServerConfig{ReuseSnapshotRecords: true})
	e := &revisionedSnapshotTestEntity{snapshotTestEntity: snapshotTestEntity{id: 5, typeName: "Tile", state: []byte{1}}, revision: 3}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CaptureSnapshot("fp"); err != nil {
		t.Fatal(err)
	}
	s.DeleteEntity(5)
	if _, err := s.reg.FlushAll(); err != nil {
		t.Fatal(err)
	}
	e.state = []byte{2} // hydrated at the same revision
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	data, err := s.CaptureSnapshot("fp")
	if err != nil {
		t.Fatal(err)
	}
	records := decodeSnapshotRecords(t, data)
	if len(records) != 1 || !bytes.Equal(records[0].StateData, []byte{3, 2}) {
		t.Fatalf("captured %+v, want revision 3 with the new state 2", records)
	}
}

// TestReuseSnapshotRecordsMatchesFullCapture captures a server with
// ReuseSnapshotRecords after state changes, space moves and removals: every
// capture holds the records of a server without it, and unchanged entities
// are not encoded again.
func TestReuseSnapshotRecordsMatchesFullCapture(t *testing.T) {
	s := NewServer(ServerConfig{ReuseSnapshotRecords: true})
	var entities []*revisionedSnapshotTestEntity
	for i := 1; i <= 6; i++ {
		e := &revisionedSnapshotTestEntity{snapshotTestEntity: snapshotTestEntity{id: int64(i), typeName: "Tile", state: []byte{byte(i)}}}
		if err := s.CreateEntityIn(SpaceID(i%2), e); err != nil {
			t.Fatal(err)
		}
		entities = append(entities, e)
	}
	check := func(step string) {
		t.Helper()
		data, err := s.CaptureSnapshotOnTick(context.Background(), "fp")
		if err != nil {
			t.Fatal(err)
		}
		want, err := snapshot.CaptureSpaced(s.reg.AppendSpaced(nil), "fp")
		if err != nil {
			t.Fatal(err)
		}
		got, wantRecords := decodeSnapshotRecords(t, data), decodeSnapshotRecords(t, want)
		sortRecords := func(r []snapshot.Record) {
			slices.SortFunc(r, func(a, b snapshot.Record) int { return int(a.EntityID - b.EntityID) })
		}
		sortRecords(got)
		sortRecords(wantRecords)
		if !reflect.DeepEqual(got, wantRecords) || data[4] != want[4] {
			t.Fatalf("%s: captured %+v (version %d), want %+v (version %d)", step, got, data[4], wantRecords, want[4])
		}
	}
	check("first")
	for _, e := range entities {
		e.encoded = 0
	}
	path := filepath.Join(t.TempDir(), "world.snap")
	if err := <-s.SaveSnapshot("fp", path); err != nil {
		t.Fatal(err)
	}
	for _, e := range entities {
		if e.encoded != 0 {
			t.Fatalf("SaveSnapshot encoded unchanged entity %d again", e.id)
		}
	}
	entities[0].state, entities[0].revision = []byte{40}, 1
	check("state change")
	for _, e := range entities {
		if want := map[bool]int{true: 2, false: 1}[e == entities[0]]; e.encoded != want {
			t.Fatalf("entity %d encoded %d times, want %d", e.id, e.encoded, want)
		}
	}
	if err := s.MoveToSpace(SpaceTransfer{To: 9, Entities: []int64{2, 3}}); err != nil {
		t.Fatal(err)
	}
	check("space move")
	if err := s.MoveToSpace(SpaceTransfer{To: 0, Entities: []int64{1, 2, 3, 4, 5, 6}}); err != nil {
		t.Fatal(err)
	}
	check("all in space 0")
	s.DeleteEntity(4)
	check("removal")
}

func TestLoadSnapshotStrictRestoresSpaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "world.snap")
	if err := <-spacedSnapshotServer(t).SaveSnapshot("fp", path); err != nil {
		t.Fatal(err)
	}
	r := NewServer(ServerConfig{})
	if err := r.LoadSnapshotStrict(path, "fp", restoreSnapshotTestEntity); err != nil {
		t.Fatal(err)
	}
	if entitySpaceOf(t, r, 4) != 0 || entitySpaceOf(t, r, 9) != 7 {
		t.Fatal("LoadSnapshotStrict did not restore spaces")
	}
	flush, err := r.reg.FlushAll()
	if err != nil || len(flush.SpawnIDs) != 2 || flush.Moves != nil {
		t.Fatalf("strict restore flush: %+v, %v", flush, err)
	}
}

func TestContentSnapshotRestoresSpaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "save.json")
	hash := strings.Repeat("b", 64)
	if err := <-spacedSnapshotServer(t).SaveContentSnapshot("fp", hash, path); err != nil {
		t.Fatal(err)
	}
	r := NewServer(ServerConfig{})
	if err := r.LoadContentSnapshot(path, "fp", hash, restoreSnapshotTestEntity); err != nil {
		t.Fatal(err)
	}
	if entitySpaceOf(t, r, 9) != 7 {
		t.Fatal("content snapshot did not restore spaces")
	}
}

func TestPhysicsCheckpointOmitsSpaceZero(t *testing.T) {
	_, _, _, c := physicsCheckpointFixture(t)
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"Space"`)) {
		t.Fatal("space-0 checkpoint entity recorded a space")
	}
}

func TestSpaceZeroRuntimeAliasesPhysicsAndNavigation(t *testing.T) {
	s := NewServer(ServerConfig{})
	if err := s.SetPhysicsWorld(&physicsTestWorld{}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSurfaceNavigation(&navigationTestBackend{revision: 1}, NavigationConfig{}); err != nil {
		t.Fatal(err)
	}
	if s.space0.physics == nil || s.space0.physics != s.physics || s.space0.navigation != s.navigation || s.navigation == nil {
		t.Fatal("Server.physics / Server.navigation must alias space 0's runtime")
	}
	if s.runtimeOf(42) != &s.space0 {
		t.Fatal("unknown entity must resolve to space 0's runtime")
	}
}
