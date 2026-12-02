package golemclient

import (
	"math"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem-go-client/pb"
)

// ServerTickClock estimates the server's current tick from the ServerTick
// frames a Golem server sends with ServerConfig.SendServerTicks: one starts
// the first reliable stream message of each tick, and an idle session gets one
// about once per second.
//
// Each frame is a sample of the server clock as seen by the client. The
// least-delayed sample of the last two seconds sets the target offset between
// the server and the local clock, so network and scheduling jitter do not move
// it. The estimate approaches the target smoothly (time constant 250 ms), or
// jumps to it when it is more than a second ahead, never decreases while
// ticks keep arriving and is never more than one tick behind the last
// received tick. It trails the server by about the one-way network latency,
// the same delay with which its updates arrive.
//
// Without ticks the estimate runs on for at most two seconds past the last
// received tick and then holds; Stale reports this. The first tick after two
// seconds or more without one, or at a local time more than 250 ms before
// one the estimator already reached (the clock went back), re-anchors the estimate on that
// tick, which may move it back: a paused server, a delayed receive queue or a
// clock step never leaves it ahead.
//
// The zero value is ready to use. It is not safe for concurrent use;
// GameClient guards its own.
type ServerTickClock struct {
	tick    uint64
	known   bool
	rate    int
	base    time.Time // local times are milliseconds since base
	arrived float64   // local time the last ServerTick arrived
	window  []tickSample
	server  float64 // estimated server ms at local ms at
	at      float64
}

type tickSample struct{ at, offset float64 }

const (
	serverTickWindowMs    = 2000.0 // how long a sample bounds the offset
	serverTickSmoothingMs = 250.0  // time constant of the approach to the target
	serverTickSnapMs      = 1000.0 // a target further ahead is taken at once
	// How far the estimate runs past the last tick, and how long without a
	// tick makes it stale and re-anchors it on the next one.
	serverTickMaxSilenceMs = 2000.0
	// A tick this much before the time the estimator reached is a clock step.
	serverTickRollbackMs = 250.0
)

// Tick returns the tick of the last received ServerTick, and false before the
// first.
func (c *ServerTickClock) Tick() (uint64, bool) { return c.tick, c.known }

// TickRate returns the server's ticks per second, or 0 before the first
// ServerTick.
func (c *ServerTickClock) TickRate() int {
	if !c.known {
		return 0
	}
	return c.rate
}

// Observe records a ServerTick received at local time now. A frame without a
// positive tick rate is ignored; a changed rate restarts the estimate.
func (c *ServerTickClock) Observe(tick uint64, tickRate int, now time.Time) {
	if tickRate <= 0 {
		return
	}
	if tickRate != c.rate {
		c.Reset()
		c.rate = tickRate
	}
	if !c.known {
		c.base = now
	}
	local := c.ms(now)
	serverMs := float64(tick) * 1000 / float64(tickRate)
	offset := serverMs - local
	// c.at is the latest local time the estimator reached (>= c.arrived); a
	// read slightly ahead of a tick's arrival stamp is not a clock step.
	if !c.known || local-c.arrived >= serverTickMaxSilenceMs || local < c.at-serverTickRollbackMs {
		// First tick, or the first after a gap or a clock step: anchor here.
		c.window = append(c.window[:0], tickSample{at: local, offset: offset})
		c.server, c.at = serverMs, local
		if !c.known || tick > c.tick {
			c.tick = tick
		}
		c.known, c.arrived = true, local
		return
	}
	for len(c.window) > 0 && c.window[len(c.window)-1].offset <= offset {
		c.window = c.window[:len(c.window)-1]
	}
	c.window = append(c.window, tickSample{at: local, offset: offset})
	c.tick = max(c.tick, tick)
	c.arrived = local
	c.advance(local)
	// At most one tick behind the last received tick: a target less than a
	// second ahead is approached smoothly, but not from further back.
	c.server = max(c.server, float64(c.tick-1)*1000/float64(c.rate))
}

// Estimate returns the estimated server tick at local time now, fractional
// (12.5 is half way through tick 12), and false before the first ServerTick.
// Successive calls never return a smaller value, also when now goes back,
// until a tick re-anchors the estimate.
func (c *ServerTickClock) Estimate(now time.Time) (float64, bool) {
	if !c.known {
		return 0, false
	}
	c.advance(c.ms(now))
	return c.server * float64(c.rate) / 1000, true
}

// Stale reports whether no ServerTick arrived in the two seconds up to now,
// so the estimate holds at most two seconds past the last tick instead of
// following the server. It is true before the first ServerTick.
func (c *ServerTickClock) Stale(now time.Time) bool {
	return !c.known || c.ms(now)-c.arrived >= serverTickMaxSilenceMs
}

// TickTime returns the local time at which the estimate reaches tick at the
// current offset (in the past for a tick already reached), and false before
// the first ServerTick.
func (c *ServerTickClock) TickTime(tick uint64) (time.Time, bool) {
	if !c.known {
		return time.Time{}, false
	}
	ms := c.at + float64(tick)*1000/float64(c.rate) - c.server
	return c.base.Add(time.Duration(ms * float64(time.Millisecond))), true
}

// Reset forgets every sample, as on a new connection.
func (c *ServerTickClock) Reset() {
	*c = ServerTickClock{window: c.window[:0]}
}

func (c *ServerTickClock) ms(t time.Time) float64 {
	return float64(t.Sub(c.base)) / float64(time.Millisecond)
}

func (c *ServerTickClock) advance(now float64) {
	dt := now - c.at
	// Time going back changes nothing; no time passing can still snap, as
	// when a burst of ticks arrives at once.
	if !(dt >= 0) {
		return
	}
	for len(c.window) > 1 && c.window[0].at < now-serverTickWindowMs {
		c.window = c.window[1:]
	}
	target := now + c.window[0].offset
	predicted := c.server + dt
	err := target - predicted
	next := target
	if err <= serverTickSnapMs {
		next = predicted + err*(1-math.Exp(-dt/serverTickSmoothingMs))
	}
	// Run on at most serverTickMaxSilenceMs past the last tick.
	next = min(next, float64(c.tick)*1000/float64(c.rate)+serverTickMaxSilenceMs)
	c.server = max(c.server, next)
	c.at = now
}

// decodeServerTick decodes ServerTick{uint64 tick = 1; uint32 tick_rate = 2}.
func decodeServerTick(data []byte) (tick uint64, tickRate int) {
	r := pb.NewReader(data)
	for !r.Done() {
		field, wire := r.Tag()
		switch {
		case field == 1 && wire == 0:
			tick = r.Uint64()
		case field == 2 && wire == 0:
			tickRate = int(r.Uint32())
		default:
			r.Skip(wire)
		}
	}
	return tick, tickRate
}

// applyServerTick records a ServerTick of dispatcher d's connection.
func (c *GameClient) applyServerTick(d *inboundDispatcher, payload []byte) {
	tick, rate := decodeServerTick(payload)
	now := c.now()
	c.mu.Lock()
	if c.inbound == d {
		c.serverClock.Observe(tick, rate, now)
	}
	c.mu.Unlock()
}

// ServerTick returns the tick of the last ServerTick received, and false
// before one arrived. A server with ServerConfig.SendServerTicks starts the
// first reliable stream message of each tick with that tick, so while an
// entity update, world update or event from the stream applies, this is the
// tick the server queued it in. Datagrams carry no tick: compact state and
// datagram-lane events apply under the last tick seen on the stream. Idle
// sessions get the tick about once per second. It resets on connect and
// disconnect, and stays false for servers that do not send ticks.
func (c *GameClient) ServerTick() (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serverClock.Tick()
}

// ServerTickRate returns the server's ticks per second, or 0 before a tick
// arrived on the connection.
func (c *GameClient) ServerTickRate() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serverClock.TickRate()
}

// EstimateServerTick returns the estimated current server tick, fractional
// (12.5 is half way through tick 12), and false before a tick arrived on the
// connection. The estimate is smoothed against network jitter, never
// decreases while ticks arrive and trails the server by about the one-way
// latency, like the updates themselves. Without ticks it runs on for at most
// two seconds past the last one and holds (ServerTickStale); the next tick
// re-anchors it, which may move it back. now comes from the client's clock
// (GameClientOptions.Now, by default time.Now).
func (c *GameClient) EstimateServerTick(now time.Time) (float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serverClock.Estimate(now)
}

// ServerTickStale reports whether no server tick arrived in the two seconds
// before now, so EstimateServerTick no longer follows the server: the server
// is paused or unreachable, or this client did not receive for a while. It is
// true until a tick arrives on the connection.
func (c *GameClient) ServerTickStale(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serverClock.Stale(now)
}

// ServerTickTime returns the time at which EstimateServerTick reaches tick
// (in the past for a tick already reached) at the current estimate, and false
// before a tick arrived on the connection.
func (c *GameClient) ServerTickTime(tick uint64) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serverClock.TickTime(tick)
}
