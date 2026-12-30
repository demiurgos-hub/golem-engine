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

func TestMovementBeforeFirstClock(t *testing.T) {
	m := &testMovementManager{}
	d := newInboundDispatcher()
	c := &GameClient{entities: m, inbound: d, now: time.Now}
	c.dispatchInboundEvent(d, inboundEvent{kind: inboundEventCompactState, data: []byte{0, 4, 128, 1, 7, 0, 0, 0, 2}})
	if len(m.samples) != 0 {
		t.Fatal("delivered without clock")
	}
	c.handleMessage(d, []byte{34, 0, 42, 0})
	if len(m.samples) != 0 {
		t.Fatal("space settle bypassed clock hold")
	}
	c.handleMessage(d, []byte{58, 8, 8, 254, 255, 255, 255, 15, 16, 60})
	if len(m.samples) != 1 || m.samples[0] != [2]uint64{1<<32 + 2, 1<<32 - 1} {
		t.Fatal(m.samples)
	}
}

func TestMovementCallbacksAcrossSpaceAndReconnect(t *testing.T) {
	first, second := &spaceChannel{}, &spaceChannel{}
	c := newSpaceClient(first, second)
	m := &testMovementManager{}
	c.entities = m
	connectSpaceClient(t, c)
	defer c.Disconnect()
	data := []byte{0, 4, 128, 1, 7, 0, 0, 0, 42}
	first.callbacks.onEventualStateMessage(data)
	first.callbacks.onMessage(spaceChangedField(3, 1))
	waitForCondition(t, "first transition", func() bool { return c.Space() == 3 })
	c.Disconnect()
	connectSpaceClient(t, c)
	first.callbacks.onEventualStateMessage(data)
	second.callbacks.onEventualStateMessage(data)
	second.callbacks.onMessage(concatFields(spaceChangedField(4, 2), []byte{58, 4, 8, 41, 16, 60}, spaceSettledField(2)))
	waitForCondition(t, "second space acknowledgement", func() bool { return len(second.sentFrames()) == 1 })
	if c.Space() != 4 || len(m.samples) != 1 || m.samples[0] != [2]uint64{42, 39} {
		t.Fatal(c.Space(), m.samples)
	}
}
