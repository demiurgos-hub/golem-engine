package golem

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

var captureSequence atomic.Uint64

// SnapshotInfo identifies a process-local capture and the Worker's local tick.
// ID is shared by all Workers and is never written to the file.
type SnapshotInfo struct {
	ID   uint64
	Tick uint64
}

// SnapshotCapture is valid only during the Worker's capture callback.
type SnapshotCapture struct {
	SnapshotInfo
	cleanup    []func()
	generation *partitionCapture
	err        error
}

// Defer registers cleanup after this Worker's serialization, including failures.
// Functions run in reverse order before the Worker resumes simulation.
func (c *SnapshotCapture) Defer(fn func()) { c.cleanup = append(c.cleanup, fn) }

func (c *SnapshotCapture) finish() {
	for _, fn := range c.cleanup {
		defer fn()
	}
}

// OnSnapshotPrepare installs a startup hook polled at the end of each tick
// until it returns true. Acknowledgement is final for this generation. Keep
// processing outstanding exchanges and prevent new ones until Snapshotting
// clears. Never wait here for another Worker. An error aborts the capture.
func (w *Worker) OnSnapshotPrepare(fn func(SnapshotInfo) (bool, error)) {
	w.snapshotPrepare = fn
	w.refreshSnapshotHooks()
}

// OnSnapshotCapture installs a startup hook called once immediately before
// freezing local entities. Stage game state by ID and publish only on success.
// Workers may run concurrently. Do not block or retain the capture handle.
func (w *Worker) OnSnapshotCapture(fn func(*SnapshotCapture) error) {
	w.snapshotCapture = fn
	w.refreshSnapshotHooks()
}

func (w *Worker) refreshSnapshotHooks() {
	g := w.gateway
	g.snapshots.hooked = false
	for _, peer := range g.workers {
		if peer.snapshotPrepare != nil || peer.snapshotCapture != nil {
			g.snapshots.hooked = true
			return
		}
	}
}

// Snapshotting reports active preparation or capture anywhere in the world.
// Games should check it under their exchange admission lock, recording both
// parties before unlocking, and report ready only after both have settled.
func (w *Worker) Snapshotting() bool {
	p := &w.gateway.snapshots
	return w.gateway.root.snapshotRequestsQueued.Load() || p.active.Load() != nil || p.direct.Load() != 0
}

// ErrSnapshotNotReady means a synchronous capture needs another tick or
// an earlier hooked capture has not finished submitting its result.
var ErrSnapshotNotReady = errors.New("golem: snapshot preparation requires another tick")

func (s *Server) newCapture(id uint64) *partitionCapture {
	ws := s.gateway.workers
	c := &partitionCapture{id: id, parts: make([]workerSnapshot, len(ws)), ready: make(chan error, len(ws)), progress: make([]atomic.Uint32, len(ws))}
	for _, w := range ws {
		if w.snapshotPrepare != nil {
			c.preparing.Add(1)
		} else {
			c.progress[w.id].Store(snapshotPrepared)
		}
	}
	return c
}

const (
	snapshotPrepared = 1
	snapshotFrozen   = 2
)

func (c *partitionCapture) prepare(w *Worker) error {
	if c.progress[w.id].Load() != 0 {
		return nil
	}
	ready, err := w.snapshotPrepare(SnapshotInfo{c.id, w.tick})
	if err != nil {
		return fmt.Errorf("Worker %d prepare: %w", w.id, err)
	}
	if ready {
		c.progress[w.id].Store(snapshotPrepared)
		c.preparing.Add(-1)
	}
	return nil
}

func (c *partitionCapture) freeze(w *Worker) (workerSnapshot, error) {
	if w.snapshotCapture != nil {
		hook := &SnapshotCapture{generation: c, SnapshotInfo: SnapshotInfo{c.id, w.tick}}
		defer hook.finish()
		err := w.snapshotCapture(hook)
		hook.generation = nil
		if err == nil {
			err = hook.err
		}
		if err != nil {
			return workerSnapshot{}, fmt.Errorf("Worker %d capture: %w", w.id, err)
		}
	}
	if w.partition == nil {
		records, err := snapshot.Freeze(w.reg.AppendIncarnated(nil), w.snapshotRecords)
		return workerSnapshot{records: records}, err
	}
	return w.freezeSnapshot()
}

func (s *Server) combineCapture(c *partitionCapture, fp string) ([]byte, error) {
	if !s.Partitioned() {
		return snapshot.EncodeWithBlocks(c.parts[0].records, nil, c.blocks, fp, false)
	}
	return combineSnapshots(c.parts, c.blocks, fp)
}

func (s *Server) captureSynchronous(id uint64, fp string) ([]byte, error) {
	p := &s.gateway.snapshots
	if !p.hooked {
		p.direct.Add(1)
		defer p.direct.Add(-1)
		if s.Partitioned() {
			parts := make([]workerSnapshot, len(s.gateway.workers))
			if err := s.freezeWorkers(parts, (*Worker).freezeSnapshot); err != nil {
				return nil, err
			}
			return combineSnapshots(parts, nil, fp)
		}
		if s.snapshotRecords != nil {
			return s.snapshotRecords.Capture(s.reg.AppendIncarnated(nil), fp)
		}
		return snapshot.CaptureSpaced(s.reg.AppendSpaced(nil), fp)
	}
	return s.captureHooked(id, fp, nil)
}

// Keep admission reserved through write submission. Only preparation and
// freezing gate gameplay. Neither hooks nor the writer run under lifeMu.
func (s *Server) captureHooked(id uint64, fp string, submit func([]byte)) ([]byte, error) {
	p := &s.gateway.snapshots
	c := s.newCapture(id)
	s.lifeMu.Lock()
	if p.busy || len(s.snapshotRequests) > 0 || p.active.Load() != nil {
		s.lifeMu.Unlock()
		return nil, fmt.Errorf("snapshot %d: capture in progress: %w", id, ErrSnapshotNotReady)
	}
	p.busy = true
	p.active.Store(c)
	s.lifeMu.Unlock()
	defer s.finishSnapshotSubmission()
	if err := s.freezeSynchronous(c); err != nil {
		return nil, err
	}
	data, err := s.combineCapture(c, fp)
	if err == nil && submit != nil {
		submit(data)
	}
	return data, err
}

func (s *Server) freezeSynchronous(c *partitionCapture) error {
	defer s.gateway.snapshots.active.Store(nil)
	id := c.id
	for _, w := range s.gateway.workers {
		if err := c.prepare(w); err != nil {
			return fmt.Errorf("snapshot %d: %w", id, err)
		}
	}
	if c.preparing.Load() != 0 {
		return c.failure(ErrSnapshotNotReady)
	}
	return s.freezeWorkers(c.parts, func(w *Worker) (workerSnapshot, error) {
		part, err := c.freeze(w)
		if err != nil {
			return workerSnapshot{}, fmt.Errorf("snapshot %d Worker %d: %w", id, w.id, err)
		}
		return part, nil
	})
}

func (s *Server) freezeWorkers(parts []workerSnapshot, freeze func(*Worker) (workerSnapshot, error)) error {
	for i, w := range s.gateway.workers {
		part, err := freeze(w)
		if err != nil {
			return err
		}
		parts[i] = part
	}
	return nil
}

func (c *partitionCapture) failure(err error) error {
	var waiting []WorkerID
	for i := range c.progress {
		if c.progress[i].Load() != snapshotFrozen {
			waiting = append(waiting, WorkerID(i))
		}
	}
	return fmt.Errorf("snapshot %d (unfinished Workers %v): %w", c.id, waiting, err)
}

func (s *Server) captureTimeout() time.Duration {
	if !s.gateway.snapshots.hooked {
		return 0
	}
	if d := s.config.SnapshotCaptureTimeout; d > 0 {
		return d
	}
	return 10 * time.Second
}
