package golem

import (
	"bytes"
	"testing"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

type compactTestEntity struct {
	replicationContractEntity
	handle         *registry.DirtyHandle
	compactFlushes int
}

func (e *compactTestEntity) BindDirtyHandle(h *registry.DirtyHandle) bool {
	e.handle = h
	return true
}

func (e *compactTestEntity) Golem_DirectFlushSelf() any { return e }
func (e *compactTestEntity) Golem_AppendFlushUpdate(dst []byte, h *registry.DirtyHandle) ([]byte, uint64, error) {
	data, err := e.FlushUpdate()
	if len(data) == 0 {
		h.ClearQueued()
	}
	return append(dst, data...), e.flushMask, err
}
func (e *compactTestEntity) Golem_AppendDeltaMask(dst []byte, _ uint64) ([]byte, error) {
	return append(dst, e.flush...), nil
}
func (e *compactTestEntity) Golem_AppendCompactFlush(dst []byte, h *registry.DirtyHandle) ([]byte, uint64) {
	e.compactFlushes++
	if len(e.flush) == 0 {
		h.ClearQueued()
		e.flushMask = 0
		return dst, 0
	}
	e.flushMask = 1
	data, _ := e.MarshalCompactDeltaMask(1)
	return append(dst, data...), 1
}

func TestCompactArenaLifecycleAndRetry(t *testing.T) {
	s, peer, stream, sid := replicationTestPeerWith(t, ServerConfig{CellSize: 8, StateUpdateLane: StateUpdateLaneDatagram})
	tick := func() {
		t.Helper()
		if err := s.runInterestTick(); err != nil {
			t.Fatal(err)
		}
	}
	e := &compactTestEntity{}
	e.id, e.full = 1, []byte("first")
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	s.AssignFOI(sid, 1, 10, 1)
	tick()
	mustReadReliableFrame(t, stream)

	// A lifecycle batch and a compact record share the same recipient.
	if err := s.CreateEntity(&interestTickEntity{id: 2, full: []byte("second")}); err != nil {
		t.Fatal(err)
	}
	e.flush = []byte("first-change")
	e.handle.Mark()
	tick()
	if data := mustReadReliableFrame(t, stream); !bytes.Contains(data, []byte("second")) {
		t.Fatalf("missing enter: %x", data)
	}
	if data := receiveReplicationDatagram(t, peer); !bytes.Contains(data, e.flush) || e.compactFlushes == 0 {
		t.Fatalf("compact record missing: %x, flushes %d", data, e.compactFlushes)
	}
	tracker := s.eventualTracker(sid)
	if len(tracker.inFlight) != 1 {
		t.Fatalf("tracked %d packets", len(tracker.inFlight))
	}
	for token := range tracker.inFlight {
		s.applyEventualStateFeedback(sid, []golemnet.EventualStateDelivery{{Token: token}})
	}
	e.flush = []byte("latest-value")
	tick()
	if data := receiveReplicationDatagram(t, peer); !bytes.Contains(data, e.flush) || tracker.hasDirty() {
		t.Fatalf("retry failed: %x", data)
	}
	s.OnUpdates(func(updates [][]byte) {
		if len(updates) != 1 || !bytes.Equal(updates[0], e.flush) {
			t.Errorf("wrong authoritative update: %x", updates)
		}
	})
	e.flush = []byte("callback")
	n := e.compactFlushes
	tick()
	if data := receiveReplicationDatagram(t, peer); !bytes.Contains(data, e.flush) || e.compactFlushes != n {
		t.Fatal("callback path bypassed")
	}
}
