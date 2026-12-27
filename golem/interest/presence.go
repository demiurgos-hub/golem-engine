package interest

import "sync/atomic"

const presenceSize = 1 << 14

// presence counts the entities a Manager tracks by a hash of their ID. Other
// goroutines read it without the Manager's lock. A zero count proves that no
// session knows an entity. Any other count may be a collision.
type presence struct{ counts [presenceSize]atomic.Int32 }

func (p *presence) slot(id int64) *atomic.Int32 {
	return &p.counts[uint64(id)*0x9E3779B97F4A7C15>>(64-14)]
}

func (p *presence) add(id int64, n int32) {
	if p != nil {
		p.slot(id).Add(n)
	}
}

// TrackPresence enables MayKnow. Call it before the first UpdateGrid.
func (m *Manager) TrackPresence() { m.presence = new(presence) }

// MayKnow reports whether a session could know the entity. It is the only
// method that is safe to call concurrently, and requires TrackPresence.
func (m *Manager) MayKnow(entityID int64) bool {
	return m.presence.slot(entityID).Load() != 0
}
