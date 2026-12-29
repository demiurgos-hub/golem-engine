package golem

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func TestSnapshotHooks(t *testing.T) {
	for _, mesh := range []bool{false, true} {
		cfg := ServerConfig{TickRate: 200, CellSize: 8, SnapshotCaptureTimeout: 120 * time.Millisecond}
		s := NewServer(cfg)
		if mesh {
			var err error
			s, err = NewPartitionedServer(cfg, threeRegions())
			if err != nil {
				t.Fatal(err)
			}
		}
		workers := s.Workers()
		var allow, fail atomic.Bool
		var prepared, cleaned atomic.Int32
		captured := make(chan uint64, 100)
		bad := errors.New("capture failed")
		for i, w := range workers {
			var last uint64
			w.OnSnapshotPrepare(func(info SnapshotInfo) (bool, error) {
				if !w.Snapshotting() || info.Tick != w.Tick() || info.ID == 0 {
					t.Error("wrong preparation context")
				}
				if i == 0 && !allow.Load() {
					return false, nil
				}
				if info.ID == last {
					t.Error("polled ready Worker again")
				}
				last = info.ID
				prepared.Add(1)
				return true, nil
			})
			w.OnSnapshotCapture(func(c *SnapshotCapture) error {
				if !w.Snapshotting() || c.Tick != w.Tick() || last != c.ID {
					t.Error("wrong capture context")
				}
				c.Defer(func() { cleaned.Add(1) })
				if fail.Load() {
					return bad
				}
				if int(prepared.Load()) < len(workers) {
					t.Error("early capture")
				}
				captured <- c.ID
				return nil
			})
		}
		if _, err := s.CaptureSnapshot("fp"); !errors.Is(err, ErrSnapshotNotReady) {
			t.Fatal(err)
		}
		allow.Store(true)
		fail.Store(true)
		if _, err := s.CaptureSnapshot("fp"); !errors.Is(err, bad) || cleaned.Load() != 1 || workers[0].Snapshotting() {
			t.Fatal(err)
		}
		fail.Store(false)
		var previous uint64
		check := func(id uint64, b []byte, err error) {
			t.Helper()
			if err != nil || id <= previous {
				t.Fatal(id, err)
			}
			previous = id
			if _, err = snapshot.Decode(b, "fp"); err != nil {
				t.Fatal(err)
			}
			for range workers {
				if got := <-captured; got != id {
					t.Fatal(got, id)
				}
			}
		}
		check(s.CaptureSnapshotWithID("fp"))
		allow.Store(false)
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		started := make(chan struct{})
		workers[0].OnTickStart(func(t uint64) {
			if t == 1 {
				close(started)
			}
		})
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		prepared.Store(0)
		if _, _, err := s.CaptureSnapshotOnTickWithID(ctx, "fp"); !errors.Is(err, context.DeadlineExceeded) || workers[0].Snapshotting() {
			t.Fatal(err)
		}
		short, stop := context.WithTimeout(ctx, 25*time.Millisecond)
		if id, _, err := s.CaptureSnapshotOnTickWithID(short, "fp"); id == 0 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(id, err)
		}
		stop()
		allow.Store(true)
		check(s.CaptureSnapshotOnTickWithID(ctx, "fp"))
		check(s.CaptureSnapshotOnTickWithID(ctx, "fp"))
		cancel()
		<-done
		check(s.CaptureSnapshotWithID("fp"))
	}
}

func TestSnapshotStalledHookRecovery(t *testing.T) {
	s, err := NewPartitionedServer(ServerConfig{TickRate: 200, CellSize: 8, SnapshotCaptureTimeout: 120 * time.Millisecond}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	ws := s.Workers()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	release := make(chan struct{})
	entered := make(chan uint64, 1)
	cleaned := make(chan uint64, 1)
	var stalled atomic.Bool
	ws[2].OnSnapshotCapture(func(c *SnapshotCapture) error {
		if !stalled.CompareAndSwap(false, true) {
			return nil
		}
		c.Defer(func() { cleaned <- c.ID })
		entered <- c.ID
		select {
		case <-release:
		case <-ctx.Done():
		}
		return c.PutBlock("late", []byte("discard"))
	})
	ready := make(chan struct{})
	ws[0].OnTickStart(func(t uint64) {
		if t == 1 {
			close(ready)
		}
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	before := ws[0].TickStats().Tick
	id, _, err := s.CaptureSnapshotOnTickWithID(ctx, "fp")
	if !errors.Is(err, context.DeadlineExceeded) || ws[1].Snapshotting() || ws[0].TickStats().Tick <= before+2 {
		t.Fatal(id, err)
	}
	select {
	case got := <-entered:
		if got != id {
			t.Fatal(got)
		}
	default:
		t.Fatal("never entered")
	}
	another := s.SaveSnapshotOnTick("fp", filepath.Join(t.TempDir(), "next"))
	close(release)
	if err := <-another; err != nil {
		t.Fatal(err)
	}
	if got := <-cleaned; got != id {
		t.Fatal(got)
	}
	_, data, err := s.CaptureSnapshotOnTickWithID(ctx, "fp")
	if err != nil || data[4] != 1 {
		t.Fatal("late callback leaked into next generation", err)
	}
}
