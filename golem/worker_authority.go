package golem

import "sync/atomic"

// A cached replica reads the same commit bit as directory readers, without
// a directory lookup on each sample. Independent deletions and subsequent
// transfers use fresh fences even after a group splits.
type authorityFence struct {
	commit atomic.Pointer[atomic.Bool]
}

// Load reports whether this authority generation has ended.
func (f *authorityFence) Load() bool {
	bit := f.commit.Load()
	return bit != nil && bit.Load()
}

func (f *authorityFence) revoke() {
	bit := new(atomic.Bool)
	bit.Store(true)
	f.commit.Store(bit)
}

type authorityChange struct {
	id             int64
	previous, next authority
}

func (w *Worker) nextAuthority(id int64, old authority, landing Point) authorityChange {
	return authorityChange{id, old, authority{
		worker: w, lifetime: old.lifetime, generation: w.gateway.version.Add(1),
		landing: landing, revoked: new(authorityFence), control: old.control,
	}}
}

// Only the active owner or the exclusive claimant publishes. No other writer can
// delete or transfer these IDs. Until the single Store(true), even readers
// seeing a staged directory entry still resolve the old owner. Collapsing
// the entries afterwards keeps later lookups independent of transfer history.
func (g *Gateway) publishAuthority(changes []authorityChange) {
	committed := new(atomic.Bool)
	for i := range changes {
		c := &changes[i]
		c.previous.revoked.commit.Store(committed)
		g.owners.Store(c.id, c)
	}
	committed.Store(true)
	for _, c := range changes {
		g.owners.Store(c.id, c.next)
	}
}

// A lifetime remains addressable while its authority is between Workers.
func (a authority) exists() bool           { return a.lifetime != 0 }
func (a authority) moving() bool           { return a.transit != nil }
func (a authority) ownedBy(w *Worker) bool { return a.worker != nil && a.worker == w }
