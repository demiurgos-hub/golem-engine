package golem

import (
	"context"
	"fmt"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

// writeSnapshotAsync is snapshot.WriteAsync; tests replace it to hold the
// background write.
var writeSnapshotAsync = snapshot.WriteAsync

// SaveSnapshot collects the full state of all persistent entities and writes an
// atomic snapshot file to path. Serialization (each entity's space and
// FullUpdate state) runs synchronously on the caller; only the file write runs
// in a background goroutine. Call it on the tick goroutine (a tick callback or
// Post) or while the server is not running so that every record's space and
// state come from the same tick; from other goroutines use SaveSnapshotOnTick.
// The returned channel receives exactly one value: nil on success or a
// non-nil error on failure.
//
// The caller is blocked for one FullUpdate per persistent entity plus one copy
// of the state bytes; BenchmarkSaveSnapshotCallerTime measures it. The capture
// is complete when SaveSnapshot returns, so entities may reuse the buffers
// their FullUpdate returned. From 4,096 entities on, the FullUpdate calls are spread
// over several goroutines while the caller waits, each entity once: FullUpdate
// must be safe to call off the tick goroutine (the connect-time entity
// snapshot already requires that) and must not share unsynchronized scratch
// state between entities.
//
// fingerprint should be the generated SchemaFingerprint constant from the
// consumer's generated code (e.g. synced.SchemaFingerprint). It is embedded in
// the file header and validated on Load to detect schema changes between saves.
// Each entity's space is recorded; the file keeps snapshot format version 1
// while every entity is in space 0 and there are no saved links or game blocks.
// Partitioned parents capture before Run or after it returns. A fatal
// Worker restoration fault disables final capture to protect prior saves. Use
// SaveSnapshotOnTick during Run. Scoped Workers return ErrPartitioned.
// Registered capture hooks may add game blocks. With hooks, a synchronous
// capture that overlaps another capture or its write submission returns an
// error wrapping ErrSnapshotNotReady. Retry on a later tick.
// Only entities and those blocks are saved, even when a
// space has physics: bodies, bindings and navigation are not (paired physics
// checkpoints save those; SaveContentSnapshot and LoadSnapshotStrict reject
// servers with physics).
//
// Before Run, a concurrent Run waits for this capture to finish before its
// first tick.
func (s *Server) SaveSnapshot(fingerprint, path string) <-chan error {
	if s.Partitioned() {
		if err := s.enterPartitionCapture(); err != nil {
			return snapshotError(err)
		}
		defer s.preRunCaptureMu.RUnlock()
		return s.saveSnapshot(fingerprint, path)
	}
	if s.enterPreRunCapture() {
		defer s.preRunCaptureMu.RUnlock()
	}
	return s.saveSnapshot(fingerprint, path)
}

// enterPreRunCapture takes the pre-Run capture read lock and reports true when
// the server has not started Run, so Run's first tick waits for the caller's
// synchronous capture; the caller releases it with preRunCaptureMu.RUnlock.
// It reports false, holding nothing, once Run has started.
func (s *Server) enterPreRunCapture() bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.life != lifecycleCreated {
		return false
	}
	s.preRunCaptureMu.RLock()
	return true
}

// saveSnapshot is SaveSnapshot without the pre-Run capture gate.
func (s *Server) saveSnapshot(fingerprint, path string) <-chan error {
	if s.gateway.snapshots.hooked {
		var result <-chan error
		_, err := s.captureHooked(captureSequence.Add(1), fingerprint, func(data []byte) { result = writeSnapshotAsync(path, data) })
		if err != nil {
			return snapshotError(err)
		}
		return result
	}
	data, err := s.captureSnapshot(fingerprint)
	if err != nil {
		return snapshotError(err)
	}
	return writeSnapshotAsync(path, data)
}

// captureSnapshot encodes every persistent entity with its space on the
// caller, the capture shared by all entity snapshot saves. With
// ServerConfig.ReuseSnapshotRecords it goes through the server's record
// cache.
func (s *Server) captureSnapshot(fingerprint string) ([]byte, error) {
	return s.captureSynchronous(captureSequence.Add(1), fingerprint)
}

// snapshotRequest is one pending SaveSnapshotOnTick call (done set) or
// CaptureSnapshotOnTick call (captured set).
type snapshotRequest struct {
	id                uint64
	ctx               context.Context // only captures whose cancellation aborts the generation
	fingerprint, path string
	done              chan error
	captured          chan capturedSnapshot
}

// capturedSnapshot is the result of a CaptureSnapshotOnTick request.
type capturedSnapshot struct {
	data []byte
	err  error
}

// SaveSnapshotOnTick is SaveSnapshot taken on the tick goroutine, so every
// record's space and state come from one tick even when called from another
// goroutine. While running, requests are processed in arrival order after
// replication and before OnTickEnd. Game preparation may span several ticks.
// Hooked requests each have their own capture ID. Before Run the capture
// runs immediately on the caller, like
// SaveSnapshot, and a concurrent Run waits for that capture before its first
// tick. Requests made once shutdown has begun, and requests still
// pending when Run returns, receive ErrServerNotRunning, so the channel never
// stays empty. The returned channel receives exactly one value: nil on
// success or a non-nil error. On a partitioned parent each Worker freezes its
// own authoritative records after replication, without waiting for its peers.
// The parent combines them off-tick. Never wait for the result on a Worker tick.
func (s *Server) SaveSnapshotOnTick(fingerprint, path string) <-chan error {
	if s.Partitioned() && s.worker != nil {
		return partitionSaveError()
	}

	s.lifeMu.Lock()
	life := s.life
	var done chan error
	switch life {
	case lifecycleRunning:
		done = make(chan error, 1)
		s.enqueueSnapshotLocked(snapshotRequest{fingerprint: fingerprint, path: path, done: done})
	case lifecycleCreated:
		// Hold Run's first tick until the capture below finishes.
		s.preRunCaptureMu.RLock()
	default:
		done = make(chan error, 1)
		done <- ErrServerNotRunning
	}
	s.lifeMu.Unlock()
	if life == lifecycleCreated {
		// Never capture under lifeMu: FullUpdate is entity code.
		defer s.preRunCaptureMu.RUnlock()
		return s.saveSnapshot(fingerprint, path)
	}
	return done
}

// drainSnapshotRequests captures every pending SaveSnapshotOnTick request on
// the tick goroutine, after the tick's replication flush. Without pending
// requests it takes no lock.
func (s *Server) drainSnapshotRequests() {
	if !s.snapshotRequestsQueued.Load() {
		return
	}
	s.lifeMu.Lock()
	pending := s.snapshotRequests
	s.snapshotRequests = nil
	s.snapshotRequestsQueued.Store(false)
	s.lifeMu.Unlock()
	for _, req := range pending {
		if req.captured != nil {
			if req.ctx != nil && req.ctx.Err() != nil {
				req.fail(req.ctx.Err())
				continue
			}
			id := req.id
			if id == 0 {
				id = captureSequence.Add(1)
			}
			data, err := s.captureSynchronous(id, req.fingerprint)
			req.captured <- capturedSnapshot{data, err}
			continue
		}
		forwardSnapshotResult(s.saveSnapshot(req.fingerprint, req.path), req.done)
	}
}

func (req snapshotRequest) fail(err error) {
	if req.captured != nil {
		req.captured <- capturedSnapshot{err: err}
	} else {
		req.done <- err
	}
}

// failSnapshotRequestsLocked answers every pending request with
// ErrServerNotRunning. Caller holds lifeMu after the loop has stopped.
func (s *Server) failSnapshotRequestsLocked() {
	for _, req := range s.snapshotRequests {
		req.fail(ErrServerNotRunning)
	}
	s.snapshotRequests = nil
	s.snapshotRequestsQueued.Store(false)
}

// CaptureSnapshot captures on the caller the entity snapshot SaveSnapshot
// would write and returns its bytes instead of writing them: a file with
// these bytes loads through LoadSnapshot like one written by
// SaveSnapshot. The bytes are owned by the caller; write them later with
// snapshot.WriteAsync, for example once state kept outside the snapshot has
// been stored elsewhere.
//
// Call it on the tick goroutine (a tick callback or Post), before Run, or once
// Run has returned (as in RunOptions.AfterServerStop), like SaveSnapshot. It
// never waits for a tick, so a tick callback can capture the snapshot and
// serialize other state in the same callback, and both come from one tick.
// With ServerConfig.ReuseSnapshotRecords it shares the record cache of every
// other entity snapshot capture. Before Run, a concurrent Run waits for this
// capture to finish before its first tick.
//
// On partitioned parents use this only before Run or after Run returns.
// During Run use CaptureSnapshotOnTick from outside the Worker loops.
// On ordinary servers the goroutine rule is not checked. Called from another goroutine while
// ticks run, it can return a snapshot that mixes ticks, for example an
// entity's state from one tick with its space from the one before. During
// shutdown, Running reports false as soon as shutdown begins, while a tick
// or a Post callback may still be executing (and may capture correctly
// itself); a caller outside the tick goroutine must wait for Run to return
// before capturing here, or use CaptureSnapshotOnTick while the server runs.
func (s *Server) CaptureSnapshot(fingerprint string) ([]byte, error) {
	_, data, err := s.CaptureSnapshotWithID(fingerprint)
	return data, err
}

// CaptureSnapshotWithID captures synchronously like CaptureSnapshot and also
// returns the process-local ID shared by the game's snapshot hooks.
func (s *Server) CaptureSnapshotWithID(fingerprint string) (uint64, []byte, error) {
	if s.Partitioned() {
		if err := s.enterPartitionCapture(); err != nil {
			return 0, nil, err
		}
		defer s.preRunCaptureMu.RUnlock()
	} else if s.enterPreRunCapture() {
		defer s.preRunCaptureMu.RUnlock()
	}
	id := captureSequence.Add(1)
	data, err := s.captureSynchronous(id, fingerprint)
	return id, data, err
}

// CaptureSnapshotOnTick is CaptureSnapshot taken on the tick goroutine for a
// caller on another goroutine: while the server is running, the request is
// queued and captured at the same point, and in the same arrival order, as
// SaveSnapshotOnTick requests, and CaptureSnapshotOnTick blocks until then.
// Never call it on the tick goroutine, which it would wait for forever; use
// CaptureSnapshot there. Before Run it captures on the caller, and a
// concurrent Run waits for that capture before its first tick. Once shutdown
// has begun it returns ErrServerNotRunning, as do requests still queued when
// the tick loop stops; capture the final state with CaptureSnapshot after Run
// has returned.
//
// When ctx ends before the capture it returns ctx.Err(); a queued capture
// still runs on the tick and its bytes are dropped. On a partitioned parent
// each Worker contributes its own local tick as in SaveSnapshotOnTick.
func (s *Server) CaptureSnapshotOnTick(ctx context.Context, fingerprint string) ([]byte, error) {
	_, data, err := s.captureOnTick(ctx, fingerprint, false)
	return data, err
}

// CaptureSnapshotOnTickWithID returns a separate capture with its hook ID.
// Cancellation aborts this request, including preparation. Never block a tick
// on this method. A nonzero ID on error identifies staging to discard.
func (s *Server) CaptureSnapshotOnTickWithID(ctx context.Context, fingerprint string) (uint64, []byte, error) {
	return s.captureOnTick(ctx, fingerprint, true)
}

func (s *Server) captureOnTick(ctx context.Context, fingerprint string, isolated bool) (uint64, []byte, error) {
	if s.Partitioned() && s.worker != nil {
		return 0, nil, ErrPartitioned
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	s.lifeMu.Lock()
	switch s.life {
	case lifecycleRunning:
		req := snapshotRequest{fingerprint: fingerprint, captured: make(chan capturedSnapshot, 1)}
		if isolated {
			req.ctx = ctx
			req.id = captureSequence.Add(1)
		}
		s.enqueueSnapshotLocked(req)
		s.lifeMu.Unlock()
		select {
		case r := <-req.captured:
			return req.id, r.data, r.err
		case <-ctx.Done():
			if isolated {
				// Don't leave a timed-out generation visible to the next game action.
				// The coordinator still owns cleanup and ordered submission.
				s.lifeMu.Lock()
				p := &s.gateway.snapshots
				if c := p.active.Load(); c != nil && c.id == req.id {
					p.active.CompareAndSwap(c, nil)
				} else {
					for i, queued := range s.snapshotRequests {
						if queued.captured == req.captured {
							s.snapshotRequests = slices.Delete(s.snapshotRequests, i, i+1)
							s.snapshotRequestsQueued.Store(len(s.snapshotRequests) > 0)
							break
						}
					}
				}
				s.lifeMu.Unlock()
			}
			return req.id, nil, ctx.Err()
		}
	case lifecycleCreated:
		s.preRunCaptureMu.RLock()
		s.lifeMu.Unlock()
		defer s.preRunCaptureMu.RUnlock()
		id := captureSequence.Add(1)
		data, err := s.captureSynchronous(id, fingerprint)
		return id, data, err
	default:
		s.lifeMu.Unlock()
		return 0, nil, ErrServerNotRunning
	}
}

// forwardSnapshotResult relays the single result of a save to done without
// blocking the tick.
func forwardSnapshotResult(result <-chan error, done chan<- error) {
	go func() { done <- <-result }()
}

// LoadSnapshot reads a snapshot file, restores all entities via the provided
// restore function, registers them with their original IDs in their recorded
// space, and advances the entity ID counter past the highest restored ID.
//
// restore should be the generated synced.RestoreEntity function. Records whose
// type is unknown to restore (it returns a non-nil error) are silently skipped—
// this is the expected behavior when an entity type has been removed from the schema.
//
// Returns snapshot.ErrFingerprintMismatch when the file was saved with a
// different schema binary layout — the caller should delete the snapshot and
// rebuild state from scratch. It does not check for physics: entities are
// recreated with CreateEntityIn and attach no bodies or navigation.
// A partitioned parent restores at startup using current regions and the
// saved lead's placement for each explicit group. Workers cannot load directly.
// Recognized entities are decoded before creation so OnSpawn can allocate IDs
// safely. Explicit groups established by OnSpawn take precedence over conflicting
// saved links. Compatible links are merged for surviving original entities.
// Game blocks require an OnSnapshotRestore handler registered before loading.
func (s *Server) LoadSnapshot(path, fingerprint string, restore func(snapshot.Record) (Entity, error)) error {
	if s.Partitioned() {
		return s.loadPartitionSnapshot(path, fingerprint, restore, false)
	}
	data, err := readSnapshotFile(path)
	if err != nil {
		return err
	}
	records, _, commit, err := s.decodeSnapshot(data, fingerprint)
	if err != nil {
		return err
	}

	var maxID int64
	entities := make([]Entity, len(records))
	for i, rec := range records {
		entity, err := restore(rec)
		if err != nil {
			// Unknown type — entity was removed from the schema; skip it.
			continue
		}
		if nilSetupEntity(entity) {
			return fmt.Errorf("snapshot: restore returned nil for entity %d (%s)", rec.EntityID, rec.TypeName)
		}
		entities[i] = entity
		maxID = max(maxID, rec.EntityID)
	}
	s.gateway.advanceEntityCounter(maxID)
	for i, entity := range entities {
		if entity == nil {
			continue
		}
		rec := records[i]
		if err := s.CreateEntityIn(rec.Space, entity); err != nil {
			return fmt.Errorf("snapshot: restoring entity %d (%s): %w", rec.EntityID, rec.TypeName, err)
		}
	}
	commit()
	return nil
}

func partitionSaveError() <-chan error { return snapshotError(ErrPartitioned) }

func snapshotError(err error) <-chan error {
	ch := make(chan error, 1)
	ch <- err
	close(ch)
	return ch
}
