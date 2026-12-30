package golem

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func TestHookedSnapshotSubmissionOrder(t *testing.T) {
	s := NewServer(ServerConfig{TickRate: 200})
	var hooks atomic.Int32
	s.Worker().OnSnapshotCapture(func(*SnapshotCapture) error { hooks.Add(1); return nil })
	assembling, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	s.gateway.snapshots.testHookRelease = func(time.Duration) { close(assembling); <-release }
	path := filepath.Join(t.TempDir(), "state")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	stopped := make(chan error, 1)
	ready := make(chan struct{})
	s.OnTickStart(func(tick uint64) {
		if tick == 1 {
			close(ready)
		}
	})
	go func() { stopped <- s.Run(ctx) }()
	defer func() { unblock(); cancel(); <-stopped }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	old := s.SaveSnapshotOnTick("old", path)
	select {
	case <-assembling:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	direct := func() error {
		result := make(chan (<-chan error), 1)
		if err := s.Post(func(s *Server) { result <- s.SaveSnapshot("new", path) }); err != nil {
			t.Fatal(err)
		}
		select {
		case ch := <-result:
			return <-ch
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	if s.Worker().Snapshotting() {
		t.Fatal("assembly blocked game admission")
	}
	if err := direct(); !errors.Is(err, ErrSnapshotNotReady) || hooks.Load() != 1 {
		t.Fatal("direct capture overtook queued save", err, hooks.Load())
	}
	unblock()
	if err := <-old; err != nil {
		t.Fatal(err)
	}
	if err := direct(); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Load(path, "new"); err != nil {
		t.Fatal(err)
	}
}

func TestHookedSnapshotDirectReservation(t *testing.T) {
	s := NewServer(ServerConfig{})
	s.Worker().OnSnapshotPrepare(func(SnapshotInfo) (bool, error) {
		if _, err := s.CaptureSnapshot("inner"); !errors.Is(err, ErrSnapshotNotReady) {
			t.Errorf("recursive capture: %v", err)
		}
		return true, nil
	})
	writer := writeSnapshotAsync
	entering, release, disk := make(chan struct{}), make(chan struct{}), make(chan error)
	unblock := sync.OnceFunc(func() { close(release) })
	defer func() { unblock(); close(disk); writeSnapshotAsync = writer }()
	writeSnapshotAsync = func(string, []byte) <-chan error { close(entering); <-release; return disk }
	result := make(chan (<-chan error), 1)
	go func() { result <- s.SaveSnapshot("one", "unused") }()
	<-entering
	if s.Worker().Snapshotting() {
		t.Error("submission blocked game admission")
	}
	if _, err := s.CaptureSnapshot("two"); !errors.Is(err, ErrSnapshotNotReady) {
		t.Error("released before submission", err)
	}
	unblock()
	ch := <-result
	if _, err := s.CaptureSnapshot("three"); err != nil {
		t.Fatal("waited for disk", err)
	}
	select {
	case <-ch:
		t.Fatal("unexpected completion")
	default:
	}
}

func TestHookedSnapshotQueuedDuringDirectCapture(t *testing.T) {
	s := NewServer(ServerConfig{TickRate: 200})
	path := filepath.Join(t.TempDir(), "state")
	results := make(chan (<-chan error), 2)
	var queued bool
	s.Worker().OnSnapshotCapture(func(*SnapshotCapture) error {
		if !queued {
			queued = true
			results <- s.SaveSnapshotOnTick("queued", path)
		}
		return nil
	})
	s.OnTickStart(func(tick uint64) {
		if tick == 1 {
			results <- s.SaveSnapshot("direct", path)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for range 2 {
		select {
		case ch := <-results:
			select {
			case err := <-ch:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if _, err := snapshot.Load(path, "queued"); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotLocalReuse(t *testing.T) {
	for _, when := range []string{"before", "across", "after"} {
		t.Run(when, func(t *testing.T) {
			ws := testWorkers(t)
			a := ws[0]
			create := func(value int) {
				e := &meshEntity{walkingEntity: person(1, -100)}
				e.private = value
				if err := a.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
			}
			create(1)
			result := queueMeshCapture(a.gateway.root)
			if when == "after" {
				a.capturePendingSnapshot()
			}
			a.DeleteEntity(1)
			if when == "across" {
				a.capturePendingSnapshot()
			}
			create(2)
			for _, w := range ws {
				w.capturePendingSnapshot()
			}
			got := <-result
			if got.err != nil {
				t.Fatal(got.err)
			}
			check := func(data []byte, want string) {
				records, err := snapshot.Decode(data, "fp")
				if err != nil || want == "" && len(records) != 0 || want != "" && (len(records) != 1 || string(records[0].StateData) != want) {
					t.Fatal(when, records, err)
				}
			}
			check(got.data, map[string]string{"after": "-100 1", "before": "-100 2"}[when])
			data, err := a.gateway.root.CaptureSnapshot("fp")
			if err != nil {
				t.Fatal(err)
			}
			check(data, "-100 2")
		})
	}
}
