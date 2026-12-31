package golem

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

type timedMover struct {
	*parityDirect
	tick uint64
}

func (e *timedMover) Golem_DirectFlushSelf() any { return e }
func (e *timedMover) Golem_AppendMovementFlush(dst []byte, h *DirtyHandle) ([]byte, uint64, uint64, error) {
	dst, mask, err := e.parityDirect.Golem_AppendCompactFlushUpdate(dst, h)
	tick, _ := e.Golem_MovementTime(mask)
	return dst, mask, tick, err
}

func (e *timedMover) Golem_MovementTime(mask uint64) (uint64, uint64) {
	if mask != 0 && mask&1 == 0 {
		return 0, e.revision
	}
	return e.tick, e.revision
}

type wrappedMover struct{ *timedMover }

func TestMovementDelivery(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		s, legacy, _, legacyID := replicationTestPeerWith(t, ServerConfig{TickRate: 60, CellSize: 8, StateUpdateLane: StateUpdateLaneDatagram, SendMovementSamples: true})
		timed, _, sid := dialReplicationQuery(t, s, "?golem_movement=1")
		if !s.config.SendServerTicks || !s.listener.SessionMovementSamples(sid) || s.listener.SessionMovementSamples(legacyID) {
			t.Fatal("negotiation")
		}
		e := &timedMover{parityDirect: &parityDirect{parityEntity: &parityEntity{}}}
		e.id = 1
		var entity Entity = e
		if wrapped {
			entity = &wrappedMover{e}
		}
		if err := s.CreateEntity(entity); err != nil {
			t.Fatal(err)
		}
		s.AssignFOI(sid, 1, 10, 1)
		s.AssignFOI(legacyID, 1, 10, 1)
		step := func(tick uint64) {
			s.tick = tick
			s.beginServerTick()
			s.movementBatch = s.MovementTick()
			if err := s.runInterestTick(); err != nil {
				t.Fatal(err)
			}
		}
		step(40)
		check := func(tick uint32, age uint16, mask byte) uint64 {
			pkt, err := netwire.DecodePacket(receiveReplicationDatagram(t, timed))
			if err != nil {
				t.Fatal(err)
			}
			frames, low, ok := netwire.SplitMovementBatch(pkt.Payload)
			rec, rest, got, valid := netwire.NextMovementRecord(frames, true)
			if !ok || low != tick || !valid || len(rest) != 0 || got != age || len(rec) < 3 || rec[2] != mask {
				t.Fatalf("tick %d age %d mask %d: %x", tick, age, mask, pkt.Payload)
			}
			return pkt.StateToken
		}
		e.tick = 41
		e.change(1)
		step(41)
		token := check(41, 1, 1)
		old, err := netwire.DecodePacket(receiveReplicationDatagram(t, legacy))
		if err != nil || int(binary.BigEndian.Uint32(old.Payload)) != len(old.Payload)-4 {
			t.Fatalf("legacy: %x %v", old.Payload, err)
		}
		// Lose movement, then publish an unrelated field. Its newer revision
		// must not retime the old movement when the tracker joins the masks.
		s.enqueueEventualStateFeedback(&Session{ID: sid}, []golemnet.EventualStateDelivery{{Token: token, Delivered: false}})
		s.applyEventualFeedbackInbox()
		e.change(2)
		step(44)
		check(44, 4, 3)
		// Two writes coalesce. A still outstanding unrelated bit travels too.
		e.tick = 45
		e.change(1)
		e.tick = 46
		e.change(1)
		step(47)
		check(47, 2, 3)
		if (e.flushes != 0) == wrapped {
			t.Fatal("wrapper bypassed")
		}
	}
}

func TestMovementReplicaTime(t *testing.T) {
	s := NewServer(ServerConfig{SendMovementSamples: true})
	s.movementBatch = 120
	v := &sample{movementTick: 105, mask: 1, compact: []byte{1, 1, 1}, full: []byte("baseline")}
	r := &replica{sample: v, incremental: true}
	if f := r.eventualFrame(s, eventualStateChange{mask: 1}); !f.fitsDatagram || f.age != 16 {
		t.Fatal(f)
	}
	if f := r.eventualFrame(s, eventualStateChange{mask: 3}); f.fitsDatagram || len(f.stream) == 0 {
		t.Fatal(f)
	}
}

func TestMovementAcrossWorkers(t *testing.T) {
	parent, err := NewPartitionedServer(ServerConfig{CellSize: 8, SendMovementSamples: true, StateUpdateLane: StateUpdateLaneDatagram}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	a, b := parent.Workers()[0], parent.Workers()[1]
	for _, w := range parent.Workers() {
		w.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte{1}, nil })
	}
	e := &timedMover{parityDirect: &parityDirect{parityEntity: &parityEntity{}}}
	e.id, e.x, e.revision = 1, -51, 1
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	parent.tick = 8
	parent.beginServerTick()
	driveWorker(t, a)
	driveWorker(t, b)
	e.tick = a.MovementTick()
	e.change(1)
	driveWorker(t, a)
	parent.tick = 12
	parent.beginServerTick()
	driveWorker(t, b)
	r := b.replicas[e.id]
	if r == nil || r.sample.movementTick != 8 {
		t.Fatalf("missing source tick: %+v", r)
	}
	if f := r.eventualFrame(b.Server, eventualStateChange{mask: 1}); !f.fitsDatagram || f.age != 5 {
		t.Fatalf("delayed projection: %+v", f)
	}
	e.x = -49
	driveWorker(t, a)
	driveWorker(t, b)
	transferred, ok := b.Get(e.id)
	if !ok || transferred != e || e.tick != 8 {
		t.Fatal("movement time lost crossing boundary")
	}
}

func TestScheduledMovementTicks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, err := NewPartitionedServer(ServerConfig{TickRate: 50, CellSize: 8, SendMovementSamples: true}, threeRegions())
		if err != nil {
			t.Fatal(err)
		}
		w := parent.Workers()[0]
		parent.tick = 1
		parent.beginServerTick()
		w.movementEpoch = time.Now()
		var ticks []uint64
		w.OnTick(func(_ float64, w *Worker) {
			before := w.MovementTick()
			ticks = append(ticks, before)
			if len(ticks) == 2 {
				// Simulate independent publication and two missed deadlines.
				time.Sleep(45 * time.Millisecond)
				parent.tick = 5
				parent.beginServerTick()
				if before != w.MovementTick() {
					t.Error("stamp changed mid-step")
				}
			}
		})
		runScheduledWorkers(t, []*Worker{w}, 110*time.Millisecond)
		if len(ticks) != 4 || ticks[0] != 2 || ticks[1] != 3 || ticks[2] != 5 || ticks[3] != 6 {
			t.Fatal(ticks)
		}
	})
}

func TestLiveMovementTicks(t *testing.T) {
	parent, err := NewPartitionedServer(ServerConfig{TickRate: 60, CellSize: 8, SendMovementSamples: true}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	workers := parent.Workers()
	done := make(chan struct{}, len(workers))
	for _, w := range workers {
		var last uint64
		w.OnTick(func(_ float64, w *Worker) {
			tick := w.MovementTick()
			if tick <= last {
				t.Errorf("worker %d: %d after %d", w.ID(), tick, last)
			}
			last = tick
			if w.Tick() == 30 {
				done <- struct{}{}
			}
		})
	}
	go func() {
		for range workers {
			select {
			case <-done:
			case <-ctx.Done():
				return
			}
		}
		cancel()
	}()
	if err := parent.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestMovementUpgradeFallback(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		s, _, _, _ := replicationTestPeerWith(t, ServerConfig{TickRate: 60, CellSize: 8, StateUpdateLane: StateUpdateLaneDatagram, SendMovementSamples: enabled})
		for _, q := range []string{"?golem_movement=1", "?golem_movement=", "?golem_movement=2", "?golem_movement=1&golem_movement=1"} {
			_, _, sid := dialReplicationQuery(t, s, q)
			if s.listener.SessionMovementSamples(sid) != (enabled && q == "?golem_movement=1") {
				t.Fatal(enabled, q)
			}
		}
	}
}

func TestMovementAcrossPacketBoundaries(t *testing.T) {
	t.Run("empty", func(t *testing.T) { checkMovementAcrossPackets(t, false) })
	t.Run("overlap", func(t *testing.T) { checkMovementAcrossPackets(t, true) })
}

func checkMovementAcrossPackets(t *testing.T, overlap bool) {
	s, _, _, _ := replicationTestPeerWith(t, ServerConfig{TickRate: 60, CellSize: 8, StateUpdateLane: StateUpdateLaneDatagram, SendMovementSamples: true})
	peer, _, sid := dialReplicationQuery(t, s, "?golem_movement=1")
	var movers [7]*timedMover
	for i := range movers {
		e := &timedMover{parityDirect: &parityDirect{parityEntity: &parityEntity{padding: 570}}}
		e.id = int64(i + 1)
		if err := s.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		movers[i] = e
	}
	s.AssignFOI(sid, 1, 16, 2)
	step := func(tick uint64) {
		s.tick = tick
		s.beginServerTick()
		s.movementBatch = tick
		if err := s.runInterestTick(); err != nil {
			t.Fatal(err)
		}
	}
	step(40)
	tracker := s.eventualTracker(sid)
	var prior uint64
	if overlap {
		prior = s.nextEventualStateToken()
		tracker.markSent(prior, []eventualStateChange{{id: 7, mask: 2}})
	}
	for i, e := range movers {
		e.tick = 41
		mask := uint64(1)
		if i == len(movers)-1 {
			mask |= 4
		} // public projection after several full packets
		e.change(mask)
	}
	step(41)
	index := s.eventualScratch.outstanding
	if !overlap && index != nil || overlap && (index == nil || index.generation != 1 || index.mask(7) != 2 || index.mask(1) != 0) {
		t.Fatal("fallback rebuilt the index after sending the prefix")
	}
	read := func(tick uint32) (uint64, []byte) {
		t.Helper()
		p, err := netwire.DecodePacket(receiveReplicationDatagram(t, peer))
		if err != nil {
			t.Fatal(err)
		}
		frames, low, ok := netwire.SplitMovementBatch(p.Payload)
		if !ok || low != tick {
			t.Fatal("batch", low, tick)
		}
		var ids []byte
		for len(frames) > 0 {
			rec, rest, age, ok := netwire.NextMovementRecord(frames, len(ids) == 0)
			wantLen, wantMask := 574, byte(1)
			if overlap && tick == 41 && len(rec) > 0 && rec[0] == 7 {
				wantLen, wantMask = 575, 3
			}
			if !ok || len(rec) != wantLen || rec[2] != wantMask || uint32(age) != tick-40 {
				t.Fatal("bad projection", len(rec), age)
			}
			ids = append(ids, rec[0])
			frames = rest
		}
		return p.StateToken, ids
	}
	var lost []byte
	var feedback []golemnet.EventualStateDelivery
	seen := map[byte]bool{}
	for i := range 4 {
		token, ids := read(41)
		changes, ok := tracker.inFlightChangesForToken(token)
		if !ok || len(changes) != len(ids) {
			t.Fatal("missing packet tracking", token, ids)
		}
		for j, ch := range changes {
			if ch.id != int64(ids[j]) || ch.mask != 1 {
				t.Fatal("repeated bits changed token ownership", ch)
			}
		}
		if i == 1 {
			lost = ids
		}
		feedback = append(feedback, golemnet.EventualStateDelivery{Token: token, Delivered: i != 1})
		for _, id := range ids {
			if seen[id] || id < 1 || id > 7 {
				t.Fatal("unexpected id", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != 7 || len(lost) != 2 {
		t.Fatal(seen, lost)
	}
	if overlap {
		if old, ok := tracker.inFlightChangesForToken(prior); !ok || len(old) != 1 || old[0].mask != 2 {
			t.Fatal("old token lost", old)
		}
		feedback = append(feedback, golemnet.EventualStateDelivery{Token: prior, Delivered: true})
	}
	slices.Reverse(feedback)
	s.enqueueEventualStateFeedback(&Session{ID: sid}, feedback)
	s.applyEventualFeedbackInbox()
	step(44)
	_, retry := read(44)
	slices.Sort(retry)
	slices.Sort(lost)
	if !slices.Equal(lost, retry) {
		t.Fatal(lost, retry)
	}
}
