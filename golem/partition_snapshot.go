package golem

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

// The pointer is the generation. A fresh slice keeps late results from an
// aborted capture isolated from the next one.
type partitionSnapshots struct {
	boundary sync.Mutex
	hooked   bool         // configured before Run
	direct   atomic.Int32 // synchronous captures without game hooks
	busy     bool         // lifeMu, includes off-tick assembly and ordered write submission
	active   atomic.Pointer[partitionCapture]
	stop     chan struct{}
	writers  sync.WaitGroup
	// Optional timing wrapper used by the live capture benchmark.
	testHookPhase   func(*Worker, time.Duration, bool)
	testHookRelease func(time.Duration)
}

type partitionCapture struct {
	id         uint64
	ctx        context.Context
	preparing  atomic.Int32
	progress   []atomic.Uint32
	blockMu    sync.Mutex
	blocks     snapshot.Blocks
	blockBytes int
	parts      []workerSnapshot
	ready      chan error
	// A delete followed by ID reuse on opposite sides of the cut can
	// produce two lifetimes, or no record at all. Track both directions.
	deleted  sync.Map // ID -> snapshotDeletion
	conflict atomic.Int64
}

type workerSnapshot struct {
	captured bool // only read or written on this Worker's tick
	records  []snapshot.Record
	links    []snapshot.AuthorityLink
}

type snapshotDeletion struct {
	worker   WorkerID
	captured bool
}

func (c *partitionCapture) checkReuse(w *Worker, id int64) {
	prior, ok := c.deleted.Load(id)
	if !ok {
		return
	}
	d := prior.(snapshotDeletion)
	// One Worker's cut can legitimately fall between deletion and recreation.
	if d.worker != w.id && d.captured != c.parts[w.id].captured {
		c.conflict.CompareAndSwap(0, id)
	}
}

func (s *Server) enterPartitionCapture() error {
	if s.worker != nil {
		return ErrPartitioned
	}
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	switch s.life {
	case lifecycleCreated, lifecycleStopped:
		for _, w := range s.gateway.workers {
			if w.fault != nil {
				return w.fault
			}
		}
		s.preRunCaptureMu.RLock()
		return nil
	default:
		return fmt.Errorf("golem: use SaveSnapshotOnTick or CaptureSnapshotOnTick on the running partitioned parent")
	}
}

// Called with lifeMu held. Only one generation may capture or submit its
// writes at a time. Requests arriving during a capture go into the next batch.
func (s *Server) enqueueSnapshotLocked(req snapshotRequest) {
	if req.id == 0 && s.gateway.snapshots.hooked {
		req.id = captureSequence.Add(1)
	}
	s.snapshotRequests = append(s.snapshotRequests, req)
	s.snapshotRequestsQueued.Store(true)
	if !s.Partitioned() && !s.gateway.snapshots.hooked {
		return
	}
	if !s.gateway.snapshots.busy && s.gateway.snapshots.active.Load() == nil {
		s.startPartitionCaptureLocked()
	}
}

func (s *Server) startPartitionCaptureLocked() {
	p := &s.gateway.snapshots
	pending := s.snapshotRequests
	n := 1
	// Never share a cancellable generation, or invoke one game's hooks for
	// another request. Ordinary, hook-free mesh saves can still share a freeze.
	if !p.hooked && pending[0].ctx == nil {
		for n < len(pending) && pending[n].ctx == nil {
			n++
		}
	}
	s.snapshotRequests = pending[n:]
	if len(s.snapshotRequests) == 0 {
		s.snapshotRequests = nil
	}
	pending = pending[:n:n]
	id := pending[0].id
	if id == 0 {
		id = captureSequence.Add(1)
	}
	c := s.newCapture(id)
	p.busy = true
	var started time.Time
	if p.testHookRelease != nil {
		started = time.Now()
	}
	ctx := pending[0].ctx
	if ctx == nil {
		ctx = context.Background()
	}
	c.ctx = ctx
	if ctx.Err() == nil {
		p.active.Store(c)
	}
	s.snapshotRequestsQueued.Store(len(s.snapshotRequests) > 0)
	timeout := s.captureTimeout()
	p.writers.Go(func() {
		err := c.wait(ctx, p.stop, timeout)
		p.active.CompareAndSwap(c, nil)
		if p.testHookRelease != nil {
			p.testHookRelease(time.Since(started))
		}
		for _, req := range pending {
			var data []byte
			captureErr := err
			if captureErr == nil {
				data, captureErr = s.combineCapture(c, req.fingerprint)
			}
			switch {
			case captureErr != nil:
				req.fail(captureErr)
			case req.captured != nil:
				req.captured <- capturedSnapshot{data: data}
			default:
				forwardSnapshotResult(writeSnapshotAsync(req.path, data), req.done)
			}
		}
		s.finishSnapshotSubmission()
	})
}

func (s *Server) finishSnapshotSubmission() {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	p := &s.gateway.snapshots
	p.busy = false
	if s.life == lifecycleRunning && len(s.snapshotRequests) > 0 {
		s.startPartitionCaptureLocked()
	}
}

func (c *partitionCapture) wait(ctx context.Context, stop <-chan struct{}, timeout time.Duration) error {
	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}

	for range c.parts {
		select {
		case <-stop:
			return c.failure(ErrServerNotRunning)
		case <-ctx.Done():
			return c.failure(ctx.Err())
		case <-deadline:
			return c.failure(context.DeadlineExceeded)
		case err := <-c.ready:
			if err != nil {
				return c.failure(err)
			}
		}
	}
	if id := c.conflict.Load(); id != 0 {
		return fmt.Errorf("snapshot: entity %d reused across Worker capture boundaries", id)
	}
	return nil
}

func (w *Worker) capturePendingSnapshot() {
	c := w.gateway.snapshots.active.Load()
	if c == nil || c.parts[w.id].captured || c.ctx != nil && c.ctx.Err() != nil {
		return
	}
	if observe := w.gateway.snapshots.testHookPhase; observe != nil {
		start := time.Now()
		defer func() { observe(w, time.Since(start), c.parts[w.id].captured) }()
	}
	if w.fault != nil {
		return
	} // Run aborts outstanding requests with ErrServerNotRunning.
	err := c.prepare(w)
	if err == nil && (c.preparing.Load() != 0 || w.gateway.snapshots.active.Load() != c || c.ctx != nil && c.ctx.Err() != nil) {
		return
	}
	var part workerSnapshot
	if err == nil && w.partition != nil {
		p := &w.gateway.snapshots
		p.boundary.Lock()
		c.progress[w.id].Store(snapshotClosing)
		busy := w.incident != 0
		p.boundary.Unlock()
		if busy {
			return
		}
	}
	if err == nil {
		part, err = c.freeze(w)
	}
	if err == nil {
		c.progress[w.id].Store(snapshotFrozen)
	}
	part.captured = true
	c.parts[w.id] = part
	// Exactly one send per Worker, even on failure. No Worker waits for a peer.
	c.ready <- err
}

func (w *Worker) freezeSnapshot() (workerSnapshot, error) {
	entities := w.reg.AppendIncarnated(nil)
	entities = slices.DeleteFunc(entities, func(e registry.IncarnatedEntity) bool { _, remote := e.Entity.(*replica); return remote })
	for _, item := range entities {
		id := item.Entity.EntityID()
		if w.gateway.authority(id).worker != w {
			return workerSnapshot{}, fmt.Errorf("snapshot: Worker %d lacks authority for entity %d", w.id, id)
		}
	}
	records, err := snapshot.Freeze(entities, w.snapshotRecords)
	if err != nil {
		return workerSnapshot{}, fmt.Errorf("snapshot: Worker %d: %w", w.id, err)
	}
	part := workerSnapshot{records: records}
	if len(w.groups) > 0 {
		saved := make(map[int64]bool, len(w.groups))
		for _, r := range records {
			if g := w.groups[r.EntityID]; g != nil {
				if g.lifetimes[r.EntityID] != w.gateway.authority(r.EntityID).lifetime {
					return workerSnapshot{}, fmt.Errorf("snapshot: stale group membership for entity %d", r.EntityID)
				}
				saved[r.EntityID] = true
			}
		}
		for _, r := range records {
			id := r.EntityID
			if g := w.groups[id]; g != nil && id != g.lead && saved[g.lead] {
				part.links = append(part.links, snapshot.AuthorityLink{Lead: g.lead, Member: id})
			}
		}
	}
	return part, nil
}

func combineSnapshots(parts []workerSnapshot, blocks snapshot.Blocks, fingerprint string) ([]byte, error) {
	var n int
	for _, part := range parts {
		n += len(part.records)
	}
	records := make([]snapshot.Record, 0, n)
	var links []snapshot.AuthorityLink
	for _, part := range parts {
		records = append(records, part.records...)
		links = append(links, part.links...)
	}
	return snapshot.EncodeWithBlocks(records, links, blocks, fingerprint, true)
}

const snapshotClosing = 3

// Order enrollment against closing either endpoint. Incident counts span
// generations, including transfers published before a save was requested.
func (w *Worker) enroll(dst *Worker) bool {
	p := &w.gateway.snapshots
	p.boundary.Lock()
	defer p.boundary.Unlock()
	if c := p.active.Load(); c != nil {
		a, b := c.progress[w.id].Load(), c.progress[dst.id].Load()
		if a == snapshotClosing || b == snapshotClosing || (a == snapshotFrozen) != (b == snapshotFrozen) {
			return false
		}
	}
	w.incident++
	dst.incident++
	return true
}
func (w *Worker) settleIncident(dst *Worker) {
	p := &w.gateway.snapshots
	p.boundary.Lock()
	w.incident--
	dst.incident--
	p.boundary.Unlock()
}
