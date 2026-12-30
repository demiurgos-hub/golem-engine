package golemclient

import "github.com/demiurgos-hub/golem-engine/internal/netwire"

// TimedEntityManager is the optional extension generated for movement_sample.
// A zero sample tick is a baseline without an interpolable time.
type TimedEntityManager interface {
	ApplyTimedUpdate(update any, batch uint64)
	ApplyTimedCompactUpdate(frame []byte, batch, sample uint64)
}

// Reconstruct the nearest epoch of a uint32 wire tick from a stream anchor.
func expandBatchTick(low uint32, anchor uint64) uint64 {
	if anchor == 0 {
		return uint64(low)
	}
	delta := int64(int32(low - uint32(anchor)))
	if delta < 0 && uint64(-delta) > anchor {
		return 0
	}
	return anchor + uint64(delta)
}

func (c *GameClient) observeMovement(d *inboundDispatcher, low uint32) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inbound != d || !c.serverClock.known {
		return
	}
	batch := expandBatchTick(low, c.serverClock.tick)
	if batch > c.serverClock.tick {
		c.serverClock.Observe(batch, c.serverClock.rate, now)
	}
}

func (c *GameClient) applyMovementFrames(d *inboundDispatcher, frames []byte, low uint32) {
	if c.entities == nil {
		return
	}
	anchor, _ := c.ServerTick()
	batch := expandBatchTick(low, anchor)
	manager, _ := c.entities.(TimedEntityManager)
	for first := true; len(frames) > 0; first = false {
		if d != nil && d.isDone() {
			return
		}
		frame, rest, age, ok := netwire.NextMovementRecord(frames, first)
		if !ok {
			return
		}
		frames = rest
		if manager == nil || age == 0 {
			c.entities.ApplyCompactUpdate(frame)
			continue
		}
		var sample uint64
		if age != 65535 && uint64(age) <= batch {
			sample = batch - uint64(age) + 1
		}
		manager.ApplyTimedCompactUpdate(frame, batch, sample)
	}
}
