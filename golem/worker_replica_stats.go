package golem

import "github.com/demiurgos-hub/golem-engine/golem/registry"

// ReplicaStats measures one Worker interval. Record and byte totals count
// successful submissions per recipient, excluding removals. Compact bytes
// include the record length, stream bytes include the ServerMessage wrapper.
// Neither includes tick stamps, transport headers or internal sample bytes.
type ReplicaStats struct {
	CompactRecords, CompactBytes         uint64
	FullRecords, FullBytes               uint64
	StreamDeltaRecords, StreamDeltaBytes uint64

	// Primary reason for each reliable full state. Initial includes incoming
	// session refreshes. Coalesced includes missed internal publications.
	Initial, Authority, Ownership, Baseline, Coalesced uint64
	Unsupported, Oversized, Recovery, Resync           uint64

	// Loss is counted before subtracting newer in-flight masks. RetriedRecords
	// counts compact submissions containing requeued fields.
	LostRecords, RetriedRecords uint64

	// Outbound peer queues, independent of player delivery. Samples excludes
	// exits. Merged and Refused count offers including exits.
	Samples, Merged, Refused uint64
}

// TakeReplicaStats returns and resets the interval counters on the Worker
// tick. Use one sampler, for example in OnTickEnd. Stats remains cumulative.
func (w *Worker) TakeReplicaStats() ReplicaStats {
	out := w.replicaStats
	w.replicaStats = ReplicaStats{}
	return out
}

// Dense descriptors reserve bits 28 and 29 above the length and below
// the two visibility flags. Bit 29 forces fallback for a retained spawn on
// the stream path and for non-compact records on the datagram path.
const replicaSlot uint32 = registry.SlotDeltaLenMask + 1
const refreshedSlot uint32 = replicaSlot << 1

func (s *Server) markReplicaStreamSlots() []replicaReason {
	if s.worker == nil || len(s.worker.replicas) == 0 {
		return nil
	}
	// Only read reasons for slots marked this tick. Full replica records
	// with identical views can use the same validated slab as deltas.
	pass := &s.worker.streamPass
	if len(pass.reasons) < len(s.slotHot) {
		pass.reasons = make([]replicaReason, len(s.slotHot))
	}
	for id, r := range s.worker.replicas {
		slot, ok := s.interest.LookupSlot(id)
		if !ok || s.slotHot[slot].AuthLenFlags == 0 {
			continue
		}
		s.slotHot[slot].AuthLenFlags |= replicaSlot
		pass.reasons[slot] = r.reason
	}
	return pass.reasons
}

type replicaVolume struct{ records, bytes uint64 }

func (v *replicaVolume) add(n int) { v.records++; v.bytes += uint64(n) }

func (s *Server) commitCompact(v replicaVolume, retries uint64) {
	if v.records == 0 {
		return
	}
	stats := &s.worker.replicaStats
	stats.CompactRecords += v.records
	stats.CompactBytes += v.bytes
	stats.RetriedRecords += retries
}

func (s *Server) commitStreamDeltas(v replicaVolume) {
	if v.records == 0 {
		return
	}
	stats := &s.worker.replicaStats
	stats.StreamDeltaRecords += v.records
	stats.StreamDeltaBytes += v.bytes
}

// Accumulate until the queue accepts the batch, including when a later
// submission in the same pass fails or the session disconnects.
type replicaStreamBatch struct {
	deltas, full replicaVolume
	reasons      [replicaResync + 1]uint64
}

// SingleChunkFrameBudget bounds both bytes and records by 32,000 per
// submission. Keep jobs small and widen only accepted chunks on each lane.
type replicaStreamChunk struct {
	deltaBytes, fullBytes uint16
	records               [replicaResync + 1]uint16
}

func (c *replicaStreamChunk) add(reason replicaReason, size uint32) {
	c.records[reason]++
	if reason == replicaDelta {
		c.deltaBytes += uint16(size)
	} else {
		c.fullBytes += uint16(size)
	}
}

func (b *replicaStreamBatch) addChunk(c *replicaStreamChunk) {
	b.deltas.records += uint64(c.records[replicaDelta])
	b.deltas.bytes += uint64(c.deltaBytes)
	if c.fullBytes != 0 {
		b.full.bytes += uint64(c.fullBytes)
		for i := replicaInitial; i <= replicaResync; i++ {
			n := uint64(c.records[i])
			b.full.records += n
			b.reasons[i] += n
		}
	}
}

func (b *replicaStreamBatch) record(s *Server, id int64, reason replicaReason, n int) {
	if s.worker == nil {
		return
	}
	r := s.worker.replicas[id]
	if r == nil {
		return
	}
	if reason == 0 {
		reason = r.reason
	}
	b.add(reason, n)
}

func (b *replicaStreamBatch) add(reason replicaReason, n int) {
	if reason == replicaDelta {
		b.deltas.add(n)
		return
	}
	b.full.add(n)
	b.reasons[reason]++
}

func (b *replicaStreamBatch) commit(s *Server) {
	s.commitStreamDeltas(b.deltas)
	if b.full.records == 0 {
		return
	}
	stats := &s.worker.replicaStats
	stats.FullRecords += b.full.records
	stats.FullBytes += b.full.bytes
	stats.Initial += b.reasons[replicaInitial]
	stats.Authority += b.reasons[replicaAuthority]
	stats.Ownership += b.reasons[replicaOwnership]
	stats.Baseline += b.reasons[replicaBaseline]
	stats.Coalesced += b.reasons[replicaCoalesced]
	stats.Unsupported += b.reasons[replicaUnsupported]
	stats.Oversized += b.reasons[replicaOversized]
	stats.Recovery += b.reasons[replicaRecovery]
	stats.Resync += b.reasons[replicaResync]
}
