package golemclient

import (
	"context"
	"math"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem-go-client/pb"
)

var clockBase = time.Unix(1000, 0)

func at(ms float64) time.Time { return clockBase.Add(time.Duration(ms * float64(time.Millisecond))) }

func near(t *testing.T, what string, got, want, eps float64) {
	t.Helper()
	if math.Abs(got-want) > eps {
		t.Fatalf("%s = %v, want %v ± %v", what, got, want, eps)
	}
}

func mustEstimate(t *testing.T, c *ServerTickClock, now time.Time) float64 {
	t.Helper()
	got, ok := c.Estimate(now)
	if !ok {
		t.Fatal("no estimate")
	}
	return got
}

func TestServerTickClockFollowsTheServer(t *testing.T) {
	var c ServerTickClock
	if _, ok := c.Estimate(at(0)); ok {
		t.Fatal("estimate before the first tick")
	}
	if _, ok := c.Tick(); ok || c.TickRate() != 0 {
		t.Fatal("tick before the first tick")
	}
	if _, ok := c.TickTime(1); ok {
		t.Fatal("tick time before the first tick")
	}
	c.Observe(100, 20, at(5000))
	if tick, ok := c.Tick(); !ok || tick != 100 || c.TickRate() != 20 {
		t.Fatalf("Tick() = %d, %t rate %d", tick, ok, c.TickRate())
	}
	near(t, "estimate", mustEstimate(t, &c, at(5000)), 100, 1e-9)
	near(t, "estimate after 500 ms", mustEstimate(t, &c, at(5500)), 110, 1e-9)
	when, _ := c.TickTime(120)
	near(t, "TickTime(120)", float64(when.Sub(clockBase))/1e6, 6000, 1e-3)
}

// Frames arrive 30-150 ms late; the estimate follows the least-delayed one,
// never goes back and trails the last tick by less than a tick.
func TestServerTickClockSmoothsJitter(t *testing.T) {
	var c ServerTickClock
	random := rand.New(rand.NewPCG(7, 7))
	last := math.Inf(-1)
	arrived := math.Inf(-1)
	for n := 1; n <= 400; n++ {
		arrived = math.Max(arrived, float64(n)*50-10000+30+random.Float64()*120)
		c.Observe(uint64(n), 20, at(arrived))
		for k := 0.0; k < 3; k++ {
			now := arrived + k*16
			estimate := mustEstimate(t, &c, at(now))
			if estimate < last {
				t.Fatalf("estimate went back from %v to %v", last, estimate)
			}
			last = estimate
			if n > 60 {
				near(t, "estimate", estimate, (now+10000-30)/50, 0.75)
			}
		}
		if n > 60 && mustEstimate(t, &c, at(arrived)) <= float64(n)-1 {
			t.Fatalf("estimate a tick or more behind tick %d", n)
		}
		if c.Stale(at(arrived)) {
			t.Fatalf("stale while ticks arrive, at tick %d", n)
		}
	}
}

func TestServerTickClockNeverDecreases(t *testing.T) {
	var c ServerTickClock
	c.Observe(10, 10, at(1000))
	last := mustEstimate(t, &c, at(1000))
	for ms := 1100.0; ms < 8000; ms += 100 {
		c.Observe(uint64((ms-400)/100), 10, at(ms))
		estimate := mustEstimate(t, &c, at(ms))
		if estimate < last {
			t.Fatalf("estimate %v < %v at %v", estimate, last, ms)
		}
		last = estimate
	}
	near(t, "converged estimate", last, (8000-100-400)/100.0, 0.5)
	if got := mustEstimate(t, &c, at(500)); got != last {
		t.Fatalf("estimate at an earlier time = %v, want %v", got, last)
	}
}

func TestServerTickClockSnapsAndResets(t *testing.T) {
	var c ServerTickClock
	c.Observe(100, 20, at(0))
	c.Observe(160, 20, at(100))
	near(t, "estimate after a 3 s step", mustEstimate(t, &c, at(100)), 160, 1e-9)
	// A small step ahead is approached smoothly: the estimate stays below the
	// newest tick, which a floor at the last received tick would not allow.
	c.Observe(164, 20, at(200))
	if got := mustEstimate(t, &c, at(200)); got <= 162 || got >= 163.5 {
		t.Fatalf("estimate after a small step = %v", got)
	}
	near(t, "estimate a second later", mustEstimate(t, &c, at(1200)), 184, 0.05)
	c.Observe(5, 0, at(250))
	if tick, _ := c.Tick(); tick != 164 {
		t.Fatalf("a frame without rate changed the tick to %d", tick)
	}
	c.Observe(30, 60, at(300))
	if tick, _ := c.Tick(); tick != 30 || c.TickRate() != 60 {
		t.Fatalf("after a new rate: tick %d rate %d", tick, c.TickRate())
	}
	near(t, "estimate after a new rate", mustEstimate(t, &c, at(300)), 30, 1e-9)
	c.Reset()
	if _, ok := c.Estimate(at(400)); ok {
		t.Fatal("estimate after Reset")
	}
}

// Reviewer's case: tick 100 at 20 Hz, a minute without ticks, then ticks
// resume at 120. The estimate holds two seconds past tick 100, reports
// stale, and re-anchors on 120 instead of staying ahead.
func TestServerTickClockHoldsAndReanchorsAfterSilence(t *testing.T) {
	var c ServerTickClock
	c.Observe(100, 20, at(0))
	if c.Stale(at(1999)) {
		t.Fatal("stale within two seconds")
	}
	near(t, "estimate after a second", mustEstimate(t, &c, at(1000)), 120, 1e-9)
	if !c.Stale(at(60000)) {
		t.Fatal("not stale after a minute")
	}
	near(t, "estimate after a minute", mustEstimate(t, &c, at(60000)), 140, 1e-9)
	c.Observe(120, 20, at(60000))
	if c.Stale(at(60000)) {
		t.Fatal("stale right after a tick")
	}
	near(t, "estimate when ticks resume", mustEstimate(t, &c, at(60000)), 120, 1e-9)
	for n := 121; n <= 130; n++ {
		c.Observe(uint64(n), 20, at(60000+float64(n-120)*50))
	}
	near(t, "estimate following the resumed ticks", mustEstimate(t, &c, at(60500)), 130, 0.5)
}

// Re-anchoring at the edges: a tick exactly two seconds after the last one,
// a tick at a local time before one the estimate was already read at, and
// a burst arriving at one instant (the estimate stays within a tick of the
// newest tick). A step back of less than 250 ms is a late read, not a clock
// step, and holds the estimate.
func TestServerTickClockReanchorsAtTheEdges(t *testing.T) {
	var c ServerTickClock
	c.Observe(100, 20, at(0))
	near(t, "estimate at the cap", mustEstimate(t, &c, at(2000)), 140, 1e-9)
	c.Observe(101, 20, at(2000))
	near(t, "estimate after exactly two silent seconds", mustEstimate(t, &c, at(2000)), 101, 1e-9)

	c = ServerTickClock{}
	c.Observe(100, 20, at(0))
	near(t, "estimate read at 1900 ms", mustEstimate(t, &c, at(1900)), 138, 1e-9)
	c.Observe(101, 20, at(1000))
	near(t, "estimate after the clock went back to 1000 ms", mustEstimate(t, &c, at(1000)), 101, 1e-9)

	c = ServerTickClock{}
	c.Observe(100, 20, at(0))
	for n := 101; n <= 120; n++ {
		c.Observe(uint64(n), 20, at(0))
	}
	if got := mustEstimate(t, &c, at(0)); got < 119 || got > 120 {
		t.Fatalf("estimate after a same-time burst through 120 = %v", got)
	}

	c = ServerTickClock{}
	c.Observe(100, 20, at(0))
	read := mustEstimate(t, &c, at(1900))
	c.Observe(101, 20, at(1800))
	if got := mustEstimate(t, &c, at(1800)); got < read {
		t.Fatalf("a late read 100 ms ahead re-anchored the estimate from %v to %v", read, got)
	}

	// A background tab: thirty seconds of ticks arrive at once.
	c = ServerTickClock{}
	c.Observe(100, 20, at(0))
	for n := 101; n <= 700; n++ {
		c.Observe(uint64(n), 20, at(30000))
	}
	if got := mustEstimate(t, &c, at(30000)); got < 699 || got > 700 {
		t.Fatalf("estimate right after the background burst = %v", got)
	}
	near(t, "estimate after catching up", mustEstimate(t, &c, at(31250)), 725, 0.2)
}

func serverTickField(tick uint64, rate uint32) []byte {
	w := &pb.Writer{}
	w.Tag(1, 0).Uint64(tick).Tag(2, 0).Uint32(rate).Tag(9, 0).Uint32(1)
	return wrapServerField(serverMessageServerTickField, w.Finish())
}

// tickEntities records the client's ServerTick while each update applies.
type tickEntities struct {
	client *GameClient
	mu     sync.Mutex
	ticks  []uint64
}

func (e *tickEntities) ApplyUpdate(any) {
	tick, _ := e.client.ServerTick()
	e.mu.Lock()
	e.ticks = append(e.ticks, tick)
	e.mu.Unlock()
}
func (e *tickEntities) ApplyCompactUpdate([]byte) {}
func (e *tickEntities) Get(int64) any             { return nil }
func (e *tickEntities) seen() []uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]uint64(nil), e.ticks...)
}

func TestGameClientServerTickLeadsTheBatch(t *testing.T) {
	first, second := &spaceChannel{}, &spaceChannel{}
	channels := []*spaceChannel{first, second}
	var mu sync.Mutex
	now := at(1000)
	entities := &tickEntities{}
	client := NewGameClient(GameClientOptions{
		EntityManager: entities,
		DecodeEntity:  func(data []byte) (any, error) { return data, nil },
		Now:           func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		CreateChannel: func(context.Context, ConnectOptions) (ReliableMessageChannel, error) {
			channel := channels[0]
			channels = channels[1:]
			channel.connected = true
			return channel, nil
		},
	})
	entities.client = client
	connectSpaceClient(t, client)
	if _, ok := client.ServerTick(); ok {
		t.Fatal("ServerTick before a tick arrived")
	}
	first.callbacks.onMessage(entityField(1, 1, "a"))
	first.callbacks.onMessage(concatFields(serverTickField(40, 20), entityField(1, 2, "b"), entityField(2, 1, "c")))
	waitForCondition(t, "batch", func() bool { return len(entities.seen()) == 3 })
	mu.Lock()
	now = at(1050)
	mu.Unlock()
	first.callbacks.onMessage(concatFields(serverTickField(41, 20), entityField(1, 3, "d")))
	waitForCondition(t, "second batch", func() bool { return len(entities.seen()) == 4 })
	if got := entities.seen(); got[0] != 0 || got[1] != 40 || got[2] != 40 || got[3] != 41 {
		t.Fatalf("ticks seen while updates applied = %v", got)
	}
	if client.ServerTickRate() != 20 {
		t.Fatalf("ServerTickRate() = %d", client.ServerTickRate())
	}
	estimate, ok := client.EstimateServerTick(at(1100))
	if !ok {
		t.Fatal("no estimate")
	}
	near(t, "EstimateServerTick", estimate, 42, 0.2)
	if client.ServerTickStale(at(1100)) || !client.ServerTickStale(at(4000)) {
		t.Fatal("ServerTickStale")
	}
	when, _ := client.ServerTickTime(41)
	near(t, "ServerTickTime(41)", float64(when.Sub(clockBase))/1e6, 1050, 1e-3)

	// A remote close forgets the clock; a new connection starts without one.
	first.callbacks.onClose(DisconnectInfo{})
	if _, ok := client.ServerTick(); ok {
		t.Fatal("ServerTick after remote close")
	}
	connectSpaceClient(t, client)
	defer client.Disconnect()
	if _, ok := client.EstimateServerTick(at(2000)); ok || client.ServerTickRate() != 0 {
		t.Fatal("clock survived a reconnect")
	}
	second.callbacks.onMessage(serverTickField(7, 30))
	waitForCondition(t, "heartbeat", func() bool { tick, _ := client.ServerTick(); return tick == 7 })
	client.Disconnect()
	if _, ok := client.ServerTick(); ok {
		t.Fatal("ServerTick after Disconnect")
	}
}
