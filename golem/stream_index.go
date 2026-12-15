package golem

import (
	"math/bits"
	"runtime"
	"slices"
	"sync"

	"github.com/demiurgos-hub/golem-engine/golem/interest"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// Only deltas certified public by the generated encoder have frames in
// this table. Negative entries require the normal per-recipient logic.
type streamIndex struct {
	arena, spare *streamArena
	dense        []int32
	slots        []streamSlot
	frames       [][]byte
	shards       [4]streamShard
}

// A slow writer can keep an earlier tick alive. Use a second arena if
// needed and retire a still-busy one instead of waiting for a connection.
type streamArena struct {
	storage []byte
	lease   golemnet.StreamLease
}

type streamSlot struct {
	id    int64
	index int
}

func (t *streamIndex) slot(id int64) *streamSlot {
	mask := len(t.slots) - 1
	for i := int(uint64(id)*0x9e3779b97f4a7c15>>32) & mask; ; i = (i + 1) & mask {
		s := &t.slots[i]
		if s.index == 0 || s.id == id {
			return s
		}
	}
}

func (t *streamIndex) build(result registry.FlushResult, public []bool, wrap func([]byte, []byte) []byte) {
	n := len(result.DeltaIDs)
	// Monotonic IDs often fit a compact direct table. Keep the sparse
	// index for arbitrarily large, widely separated or negative IDs.
	high := uint64(0)
	for _, id := range result.DeltaIDs {
		high = max(high, uint64(id))
	}
	for _, id := range result.SpawnIDs {
		high = max(high, uint64(id))
	}
	if high <= uint64(16*(n+len(result.SpawnIDs))) && high < 1<<24 {
		t.dense = slices.Grow(t.dense[:0], int(high)+1)[:high+1]
		clear(t.dense)
	} else {
		t.dense = t.dense[:0]
		size := 1 << bits.Len(uint(n+len(result.SpawnIDs))*2)
		t.slots = slices.Grow(t.slots[:0], size)[:size]
		clear(t.slots)
	}
	clear(t.frames)
	t.frames = slices.Grow(t.frames[:0], n)[:n]
	if t.arena != nil && t.arena.lease.Busy() {
		t.arena, t.spare = t.spare, t.arena
	}
	if t.arena == nil || t.arena.lease.Busy() {
		t.arena = new(streamArena)
	}
	block := t.arena.storage[:0]
	for i, id := range result.DeltaIDs {
		if !public[i] {
			t.put(id, -1)
			continue
		}
		data := result.Deltas[i]

		start := len(block)
		block = wrap(block, data)
		t.frames[i] = block[start:len(block):len(block)]
		t.put(id, i+1)
	}
	t.arena.storage = block[:0]
	if cap(block) > 4<<20 {
		t.arena.storage = nil
	}
	for _, id := range result.SpawnIDs {
		t.put(id, -1)
	}
}

func (t *streamIndex) put(id int64, index int) {
	if len(t.dense) > 0 {
		t.dense[id] = int32(index)
		return
	}
	*t.slot(id) = streamSlot{id, index}
}

func (t *streamIndex) lookup(id int64) ([]byte, bool) {
	var i int
	if len(t.dense) > 0 {
		if uint64(id) >= uint64(len(t.dense)) {
			return nil, true
		}
		i = int(t.dense[id])
	} else {
		i = t.slot(id).index
	}
	if i <= 0 {
		return nil, i == 0
	}
	return t.frames[i-1], true
}

// Each shard writes only independent ordered streams. Any session needing
// lifecycle, ownership or custom encoding stays on the tick goroutine.
type streamShard struct {
	frames   [][]byte
	fallback []*Session
	total    eventualStateSendStats
	err      error
}

// sendInterestStream completes all enqueues before observers and heartbeats.
// The immutable index and session diff snapshot last until the join.
func (s *Server) sendInterestStream(tick *replicationTick, diffs map[int64]*interest.Diff) (eventualStateSendStats, error) {
	sessions := s.listener.AppendSessions(tick.sessions[:0])
	tick.sessions = sessions
	defer clear(sessions)
	t := tick.public
	var total eventualStateSendStats
	count := min(len(t.shards), runtime.GOMAXPROCS(0), max(1, len(sessions)/256))
	if count == 1 {
		t.shards[0].send(t, diffs, sessions, false)
	} else {
		// Handle lifecycle decisions on the tick while the independent
		// sessions enqueue their deltas. A session belongs to one path only.
		var wg sync.WaitGroup
		for i := range count {
			part := sessions[i*len(sessions)/count : (i+1)*len(sessions)/count]
			wg.Go(func() { t.shards[i].send(t, diffs, part, true) })
		}
		var lifecycleErr error
		for _, session := range sessions {
			d := diffs[session.ID]
			if d == nil || (len(d.Entered) == 0 && len(d.Exited) == 0) {
				continue
			}
			sent, _, err := s.deliverReplicationDiff(session.ID, session.TransportKind(), *d, tick, nil, replicationFOI, sessionSpacePlan{})
			if err != nil {
				lifecycleErr = err
				break
			}
			total.add(sent)
		}
		wg.Wait()
		if lifecycleErr != nil {
			return total, lifecycleErr
		}
	}
	for i := range count {
		sh := &t.shards[i]
		total.add(sh.total)
		if sh.err != nil {
			return total, sh.err
		}
		for _, session := range sh.fallback {
			sent, _, err := s.deliverReplicationDiff(session.ID, session.TransportKind(), *diffs[session.ID], tick, nil, replicationFOI, sessionSpacePlan{})
			if err != nil {
				return total, err
			}
			total.add(sent)
		}
		clear(sh.fallback)
	}
	return total, nil
}

func (sh *streamShard) send(t *streamIndex, diffs map[int64]*interest.Diff, sessions []*Session, skipLifecycle bool) {
	sh.total = eventualStateSendStats{}
	sh.err = nil
	sh.fallback = sh.fallback[:0]
	frames := sh.frames[:0]
	defer func() { clear(frames[:cap(frames)]); sh.frames = frames[:0] }()
	for _, session := range sessions {
		d := diffs[session.ID]
		if d == nil {
			continue
		}
		ordinary := len(d.Entered) == 0 && len(d.Exited) == 0
		if !ordinary && skipLifecycle {
			continue
		}
		if ordinary {
			frames = frames[:0]
			for _, id := range d.Stayed {
				data, ok := t.lookup(id)
				if !ok {
					ordinary = false
					break
				}
				if data != nil {
					frames = append(frames, data)
				}
			}
		}
		if !ordinary {
			sh.fallback = append(sh.fallback, session)
			continue
		}
		if len(frames) == 0 {
			continue
		}
		chunks, err := golemnet.ReliableStreamWriteChunkCount(session.TransportKind(), frames)
		if err != nil {
			sh.err = err
			return
		}
		session.SendSharedBatch(frames, &t.arena.lease)
		sh.total.streamBatchedFrames += len(frames)
		sh.total.streamWireMsgs += chunks
	}
}
