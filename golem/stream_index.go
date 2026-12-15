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
	slots  []streamSlot
	frames [][]byte
	shards [4]streamShard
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
	size := 1 << bits.Len(uint(n+len(result.SpawnIDs))*2)
	t.slots = slices.Grow(t.slots[:0], size)[:size]
	clear(t.slots)
	clear(t.frames)
	t.frames = slices.Grow(t.frames[:0], n)[:n]
	// Blocks are immutable after enqueue and never recycled while the
	// network may retain a slice. Bound retention by a slow connection.
	var block []byte
	for i, id := range result.DeltaIDs {
		if !public[i] {
			*t.slot(id) = streamSlot{id, -1}
			continue
		}
		data := result.Deltas[i]
		if cap(block)-len(block) < len(data)+6 {
			block = make([]byte, 0, max(len(data)+6, min(16384, (n-i)*32)))
		}
		start := len(block)
		block = wrap(block, data)
		t.frames[i] = block[start:len(block):len(block)]
		*t.slot(id) = streamSlot{id, i + 1}
	}
	for _, id := range result.SpawnIDs {
		*t.slot(id) = streamSlot{id, -1}
	}
}

func (t *streamIndex) lookup(id int64) ([]byte, bool) {
	i := t.slot(id).index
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
	count := min(len(t.shards), runtime.GOMAXPROCS(0), max(1, len(sessions)/256))
	if count == 1 {
		t.shards[0].send(t, diffs, sessions)
	} else {
		t.scatter(diffs, sessions, count)
	}
	var total eventualStateSendStats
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

func (t *streamIndex) scatter(diffs map[int64]*interest.Diff, sessions []*Session, count int) {
	var wg sync.WaitGroup
	for i := 1; i < count; i++ {
		part := sessions[i*len(sessions)/count : (i+1)*len(sessions)/count]
		wg.Go(func() { t.shards[i].send(t, diffs, part) })
	}
	t.shards[0].send(t, diffs, sessions[:len(sessions)/count])
	wg.Wait()
}

func (sh *streamShard) send(t *streamIndex, diffs map[int64]*interest.Diff, sessions []*Session) {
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
		session.SendBatch(frames)
		sh.total.streamBatchedFrames += len(frames)
		sh.total.streamWireMsgs += chunks
	}
}
