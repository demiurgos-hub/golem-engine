package golemclient

import (
	"testing"
	"time"
)

type testMovementManager struct {
	EntityManagerLike
	samples [][2]uint64
}

func (m *testMovementManager) ApplyTimedUpdate(any, uint64) {}
func (m *testMovementManager) ApplyCompactUpdate([]byte)    { m.samples = append(m.samples, [2]uint64{}) }
func (m *testMovementManager) ApplyTimedCompactUpdate(_ []byte, b, s uint64) {
	m.samples = append(m.samples, [2]uint64{b, s})
}

func TestMovementBatchRollover(t *testing.T) {
	m := &testMovementManager{}
	d := newInboundDispatcher()
	c := &GameClient{entities: m, inbound: d, now: time.Now}
	c.serverClock.Observe(1<<32-2, 60, time.Now())
	c.observeMovement(d, 2)
	c.handleCompactStateBatch(d, []byte{0, 4, 128, 1, 7, 0, 0, 0, 1, 8, 255, 255, 0, 1, 9, 0, 0, 0, 2})
	const batch = 1<<32 + 2
	if tick, _ := c.ServerTick(); tick != batch || len(m.samples) != 3 || m.samples[0] != [2]uint64{batch, batch - 3} || m.samples[1] != [2]uint64{} || m.samples[2] != [2]uint64{batch, 0} {
		t.Fatal(tick, m.samples)
	}
}
