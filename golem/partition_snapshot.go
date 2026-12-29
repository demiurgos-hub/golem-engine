package golem

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

// The pointer is the generation. A fresh slice keeps late results from an
// aborted capture isolated from the next one.
type partitionSnapshots struct {
	active  atomic.Pointer[partitionCapture]
	stop    chan struct{}
	writers sync.WaitGroup
	// Optional timing wrapper used by the live capture benchmark.
	testHookFreeze func(*Worker) (workerSnapshot, error)
}

type partitionCapture struct {
	parts []workerSnapshot
	ready chan error
	// A delete followed by ID reuse on opposite sides of the cut can
	// produce two lifetimes, or no record at all. Track both directions.
	deleted  sync.Map // ID -> whether the deleting Worker had captured
	conflict atomic.Int64
}

type workerSnapshot struct {
	captured bool // only read or written under this Worker's gate
	records  []snapshot.Record
	links    []snapshot.AuthorityLink
}

func (c *partitionCapture) checkReuse(w *Worker, id int64) {
	if prior, ok := c.deleted.Load(id); ok && prior.(bool) != c.parts[w.id].captured {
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
		s.preRunCaptureMu.RLock()
		return nil
	default:
		return fmt.Errorf("golem: use SaveSnapshotOnTick or CaptureSnapshotOnTick on the running partitioned parent")
	}
}

// Called with lifeMu held. Only one generation may capture or submit its
// writes at a time. Requests arriving during a capture go into the next batch.
func (s *Server) enqueueSnapshotLocked(req snapshotRequest) {
	s.snapshotRequests = append(s.snapshotRequests, req)
	if !s.Partitioned() {
		s.snapshotRequestsQueued.Store(true)
		return
	}
	if s.gateway.snapshots.active.Load() == nil {
		s.startPartitionCaptureLocked()
	}
}

func (s *Server) startPartitionCaptureLocked() {
	n := len(s.gateway.workers)
	c := &partitionCapture{parts: make([]workerSnapshot, n), ready: make(chan error, n)}
	pending := s.snapshotRequests
	s.snapshotRequests = nil
	p := &s.gateway.snapshots
	p.active.Store(c)
	p.writers.Go(func() {
		err := c.wait(p.stop)
		for _, req := range pending {
			var data []byte
			captureErr := err
			if captureErr == nil {
				data, captureErr = combineSnapshots(c.parts, req.fingerprint)
			}
			switch {
			case req.captured != nil:
				req.captured <- capturedSnapshot{data, captureErr}
			case captureErr != nil:
				req.done <- captureErr
			default:
				forwardSnapshotResult(writeSnapshotAsync(req.path, data), req.done)
			}
		}
		s.lifeMu.Lock()
		defer s.lifeMu.Unlock()
		p.active.Store(nil)
		if s.life == lifecycleRunning && len(s.snapshotRequests) > 0 {
			s.startPartitionCaptureLocked()
		}
	})
}

func (c *partitionCapture) wait(stop <-chan struct{}) error {
	for range c.parts {
		select {
		case <-stop:
			return ErrServerNotRunning
		case err := <-c.ready:
			if err != nil {
				return err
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
	if c == nil || c.parts[w.id].captured {
		return
	}
	freeze := w.gateway.snapshots.testHookFreeze
	if freeze == nil {
		freeze = (*Worker).freezeSnapshot
	}
	part, err := freeze(w)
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

// capturePartition is the synchronous, quiescent path before or after Run.
func (s *Server) capturePartition(fingerprint string) ([]byte, error) {
	parts := make([]workerSnapshot, len(s.gateway.workers))
	for i, w := range s.gateway.workers {
		part, err := w.freezeSnapshot()
		if err != nil {
			return nil, err
		}
		parts[i] = part
	}
	return combineSnapshots(parts, fingerprint)
}

func combineSnapshots(parts []workerSnapshot, fingerprint string) ([]byte, error) {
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
	return snapshot.EncodePartition(records, links, fingerprint)
}
