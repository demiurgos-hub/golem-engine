package golem

import (
	"math/bits"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/interest"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// Only deltas certified public by the generated encoder have frames in
// this table. Negative entries require the normal per-recipient logic.
type streamIndex struct {
	slots  []streamSlot
	frames [][]byte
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

// sendInterestStream handles an ordinary ordered stream pass. Lifecycle
// changes, non-public fields and replacement spawns still go through the
// recipient-aware path. No queued batch references the scratch slice.
func (s *Server) sendInterestStream(tick *replicationTick, diffs map[int64]*interest.Diff) (eventualStateSendStats, error) {
	var total eventualStateSendStats
	tick.sessions = s.listener.AppendSessions(tick.sessions[:0])
	defer clear(tick.sessions)
	frames := tick.streamFrames[:0]
	defer func() { clear(frames[:cap(frames)]); tick.streamFrames = frames[:0] }()
	for _, session := range tick.sessions {
		d := diffs[session.ID]
		if d == nil {
			continue
		}
		transport := session.TransportKind()
		ordinary := len(d.Entered) == 0 && len(d.Exited) == 0
		if ordinary {
			frames = frames[:0]
			for _, id := range d.Stayed {
				data, ok := tick.public.lookup(id)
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
			sent, _, err := s.deliverReplicationDiff(session.ID, transport, *d, tick, nil, replicationFOI, sessionSpacePlan{})
			if err != nil {
				return total, err
			}
			total.add(sent)
			continue
		}
		if len(frames) == 0 {
			continue
		}
		chunks, err := golemnet.ReliableStreamWriteChunkCount(transport, frames)
		if err != nil {
			return total, err
		}
		session.SendBatch(frames)
		total.streamBatchedFrames += len(frames)
		total.streamWireMsgs += chunks
	}
	return total, nil
}
