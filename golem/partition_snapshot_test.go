package golem

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

type meshEntity struct {
	*walkingEntity
	transient bool
	fail      bool
}

func (e *meshEntity) IsPersistent() bool           { return !e.transient }
func (e *meshEntity) ReusableSnapshotRecord() bool { return true }
func (e *meshEntity) FullUpdate() ([]byte, error) {
	if e.fail {
		return nil, errors.New("capture failure")
	}
	return []byte(fmt.Sprintf("%g %d", e.x, e.private)), nil
}
func (e *meshEntity) PublicFullUpdate() ([]byte, error)        { return []byte("public"), nil }
func (e *meshEntity) PublicReplicationMask(mask uint64) uint64 { return mask }

func queueMeshCapture(s *Server) <-chan capturedSnapshot {
	result := make(chan capturedSnapshot, 1)
	s.lifeMu.Lock()
	s.enqueueSnapshotLocked(snapshotRequest{fingerprint: "fp", captured: result})
	s.lifeMu.Unlock()
	return result
}

func TestPartitionSnapshotHandoff(t *testing.T) {
	for mask := 0; mask < 4; mask++ {
		for _, teleport := range []bool{false, true} {
			t.Run(fmt.Sprintf("mask=%d/teleport=%t", mask, teleport), func(t *testing.T) {
				ws := testWorkers(t)
				src, dst := ws[0], ws[1]
				groupPeople(t, src, 1, 2)
				if err := src.SetAuthorityGroup(1, 2); err != nil {
					t.Fatal(err)
				}
				result := queueMeshCapture(src.gateway.root)
				if mask&1 != 0 {
					src.capturePendingSnapshot()
				}
				if mask&2 != 0 {
					dst.capturePendingSnapshot()
				}
				var done <-chan error
				if teleport {
					done = src.Teleport(1, TeleportTarget{Position: p.Vec3{X: 1}})
				} else {
					e, _ := src.Get(1)
					e.(PositionWriter).SetPosition(1, 0)
					follower, _ := src.Get(2)
					follower.(PositionWriter).SetPosition(2, 0)
					src.offerCrossing(1, dst.ID())
				}
				acceptGroup(t, dst)
				deferred := mask == 1 || mask == 2
				if _, local := src.Get(1); local != deferred || src.Stats().Rejected != 0 {
					t.Fatalf("local=%v, stats=%+v", local, src.Stats())
				}
				if deferred {
					if len(src.outgoing) != 2 || len(dst.pending) != 1 {
						t.Fatal("lost reservation")
					}
					select {
					case <-done:
						t.Fatal("premature completion")
					default:
					}
				}
				src.capturePendingSnapshot()
				dst.capturePendingSnapshot()
				dst.acceptPending()
				if done != nil {
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
				if dst.Len() != 2 || src.Len() != 0 {
					t.Fatal("handoff did not finish")
				}
				// Both captured, so an immediate reversal is also safe.
				reverse := dst.Teleport(1, TeleportTarget{Position: p.Vec3{X: -97}})
				acceptGroup(t, src)
				if err := <-reverse; err != nil {
					t.Fatal(err)
				}
				ws[2].capturePendingSnapshot()
				got := <-result
				records, links, err := snapshot.DecodePartition(got.data, "fp")
				if got.err != nil || err != nil || len(records) != 2 || len(links) != 1 || links[0] != (snapshot.AuthorityLink{Lead: 1, Member: 2}) {
					t.Fatal(got.err, err, records, links)
				}
			})
		}
	}
}

func TestPartitionSnapshotConflictingLifetime(t *testing.T) {
	for _, oldCaptured := range []bool{true, false} {
		ws := testWorkers(t)
		groupPeople(t, ws[0], 1)
		result := queueMeshCapture(ws[0].gateway.root)
		if oldCaptured {
			ws[0].capturePendingSnapshot()
		} else {
			ws[1].capturePendingSnapshot()
		}
		ws[0].DeleteEntity(1)
		groupPeople(t, ws[1], 1)
		for _, w := range ws {
			w.capturePendingSnapshot()
		}
		if got := <-result; got.err == nil || !strings.Contains(got.err.Error(), "reused") || got.data != nil {
			t.Fatal(got)
		}
	}
}

func TestPartitionSnapshotSelection(t *testing.T) {
	s, err := NewPartitionedServer(ServerConfig{CellSize: 8, ReuseSnapshotRecords: true}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	ws := s.Workers()
	w := ws[0]
	var first *meshEntity
	for i := int64(1); i <= 5; i++ {
		e := &meshEntity{walkingEntity: person(i, -51), transient: i == 3 || i == 4}
		if i == 1 {
			first = e
		}
		if err := w.CreateEntity(e, 91); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.SetAuthorityGroup(1, 2, 3); err != nil {
		t.Fatal(err)
	}
	if err := w.SetAuthorityGroup(4, 5); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, w)
	driveWorker(t, ws[1])
	if _, ok := ws[1].Replica(1); !ok {
		t.Fatal("missing test replica")
	}
	if err := w.reg.AddProvisional(person(6, -51)); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		data, err := s.CaptureSnapshot("fp")
		if err != nil {
			t.Fatal(err)
		}
		records, links, err := snapshot.DecodePartition(data, "fp")
		if err != nil || len(records) != 3 || len(links) != 1 || links[0] != (snapshot.AuthorityLink{Lead: 1, Member: 2}) {
			t.Fatal(records, links, err)
		}
		for _, r := range records {
			if r.EntityID == 1 && string(r.StateData) != fmt.Sprintf("-51 %d", want) {
				t.Fatalf("wrong private state %q", r.StateData)
			}
			if r.EntityID != 1 && r.EntityID != 2 && r.EntityID != 5 {
				t.Fatal(r)
			}
		}
	}
	check(777)
	check(777)
	w.DeleteEntity(1)
	first.private = 42
	if err := w.CreateEntity(first); err != nil {
		t.Fatal(err)
	}
	if err := w.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	check(42)
	first.bump()
	first.fail = true
	path := filepath.Join(t.TempDir(), "world")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-s.SaveSnapshotOnTick("fp", path); err == nil {
		t.Fatal("accepted failed capture")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "old" {
		t.Fatal(data, err)
	}
}

func TestPartitionSnapshotLiveShutdown(t *testing.T) {
	s, err := NewPartitionedServer(ServerConfig{CellSize: 8, TickRate: 200}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	ws := s.Workers()
	groupPeople(t, ws[0], 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	blocked, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	ws[2].OnTick(func(_ float64, w *Worker) {
		if w.Tick() == 1 {
			close(blocked)
			<-release
		}
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := s.CaptureSnapshot("fp"); err == nil || !strings.Contains(err.Error(), "CaptureSnapshotOnTick") {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "world")
	saved := s.SaveSnapshotOnTick("fp", path)
	second := s.SaveSnapshotOnTick("fp", path)
	live := make(chan struct{})
	var ticks int
	var check func()
	check = func() {
		ticks++
		if ticks >= 4 {
			close(live)
			return
		}
		if err := ws[0].Post(func(*Server) { check() }); err != nil {
			t.Error(err)
		}
	}
	if err := ws[0].Post(func(*Server) { check() }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-live:
	case <-ctx.Done():
		t.Fatal("stalled peer blocked simulation")
	}
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if _, err := s.CaptureSnapshotOnTick(short, "fp"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	cancel()
	for _, ch := range []<-chan error{saved, second} {
		select {
		case err := <-ch:
			if !errors.Is(err, ErrServerNotRunning) {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("pending save stranded")
		}
	}
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := <-s.SaveSnapshot("fp", path); err != nil {
		t.Fatal(err)
	}
	if err := <-s.SaveSnapshotOnTick("fp", path); !errors.Is(err, ErrServerNotRunning) {
		t.Fatal(err)
	}
	if records, err := snapshot.Load(path, "fp"); err != nil || len(records) != 1 {
		t.Fatal(records, err)
	}
}
