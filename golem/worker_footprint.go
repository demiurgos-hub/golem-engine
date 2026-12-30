package golem

import (
	"maps"
	"math"
	"sync"
	"sync/atomic"

	"github.com/demiurgos-hub/golem-engine/golem/interest"
)

// A group can keep an avatar arbitrarily far outside its Worker's region.
// Extra coverage is the union of WorkerFOI circles there. Session-specific
// radius, hysteresis and policy still apply to each actual entity position.
type workerFootprint struct {
	bounds  interest.Rect
	centers map[int64]Point
	cells   map[Point][]Point
}

type footprintState struct {
	published   atomic.Pointer[workerFootprint]
	publishing  atomic.Uint64
	inherited   sync.Map // inheritedSubscription -> struct{}, coalesced until next publication
	pending     map[int64]Point
	peers       []*workerFootprint
	staticRects int
	changed     peerSet
}

func (f *workerFootprint) contains(id int64) bool {
	if f == nil {
		return false
	}
	_, ok := f.centers[id]
	return ok
}

func (f *footprintState) include(id int64, q Point) {
	if f.pending == nil {
		f.pending = make(map[int64]Point)
	}
	f.pending[id] = q
}

func footprintCell(q Point, radius float64) Point {
	return Point{math.Floor(q.X / radius), math.Floor(q.Y / radius)}
}

// Keep published slices and maps immutable. Moving an entity inside its
// home region needs no extra storage or cross-Worker notification.
func (w *Worker) publishFootprint() {
	f := &w.footprint
	old := f.published.Load()
	if len(f.pending) == 0 {
		if old != nil {
			f.published.Store(nil)
		}
		return
	}
	if old != nil && maps.Equal(old.centers, f.pending) {
		return
	}
	next := &workerFootprint{centers: maps.Clone(f.pending)}
	radius := w.partition.margin
	if len(f.pending) > 8 && radius > 0 {
		next.cells = make(map[Point][]Point)
	}
	first := true
	for _, q := range f.pending {
		if first {
			next.bounds = interest.Rect{MinX: q.X, MinY: q.Y, MaxX: q.X, MaxY: q.Y}
			first = false
		}
		b := &next.bounds
		b.MinX, b.MinY = min(b.MinX, q.X), min(b.MinY, q.Y)
		b.MaxX, b.MaxY = max(b.MaxX, q.X), max(b.MaxY, q.Y)
		if next.cells != nil {
			cell := footprintCell(q, radius)
			next.cells[cell] = append(next.cells[cell], q)
		}
	}
	b := &next.bounds
	b.MinX, b.MinY = math.Nextafter(b.MinX-radius, math.Inf(-1)), math.Nextafter(b.MinY-radius, math.Inf(-1))
	b.MaxX, b.MaxY = math.Nextafter(b.MaxX+radius, math.Inf(1)), math.Nextafter(b.MaxY+radius, math.Inf(1))
	f.published.Store(next)
}

func (f *workerFootprint) sees(q Point, radius float64) bool {
	if f == nil || q.X < f.bounds.MinX || q.X > f.bounds.MaxX || q.Y < f.bounds.MinY || q.Y > f.bounds.MaxY {
		return false
	}
	if f.cells == nil {
		for _, center := range f.centers {
			d := center.sub(q)
			if d.dot(d) <= radius*radius {
				return true
			}
		}
		return false
	}
	cell := footprintCell(q, radius)
	for x := -1; x <= 1; x++ {
		for y := -1; y <= 1; y++ {
			for _, center := range f.cells[Point{cell.X + float64(x), cell.Y + float64(y)}] {
				d := center.sub(q)
				if d.dot(d) <= radius*radius {
					return true
				}
			}
		}
	}
	return false
}

// Use one snapshot per peer for both the conservative grid pass and exact
// publication. Even an unchanged reporter may need an enter or exit when a
// remote member moves. With no outlying members, keep the static grid path.
func (w *Worker) refreshFootprints() {
	f := &w.footprint
	f.changed.near = 0
	clear(f.changed.far)
	for i, peer := range w.gateway.workers {
		if peer == w {
			continue
		}
		remote := peer.footprint.published.Load()
		if f.peers == nil {
			if remote == nil {
				continue
			}
			f.peers = make([]*workerFootprint, len(w.gateway.workers))
			f.staticRects = len(w.reach.Peers)
		}
		if f.peers[i] != remote {
			f.peers[i] = remote
			f.changed.set(peer.id, true)
		}
	}
	if !f.changed.empty() {
		w.reach.Peers = w.reach.Peers[:f.staticRects]
		for _, remote := range f.peers {
			if remote != nil {
				w.reach.Peers = append(w.reach.Peers, remote.bounds)
			}
		}
	}
	clear(f.pending)
}

func (w *Worker) seesLanding(q Point) bool {
	return w.partition.sees(w.id, q) || w.footprint.published.Load().sees(q, w.partition.margin)
}

func (tx *workerTransfer) moveFootprint() {
	if tx.dst.partition == nil {
		return
	}
	for _, m := range tx.members {
		delete(tx.dst.footprint.pending, m.id)
		if m.id != tx.lead {
			tx.dst.includeOutlier(m.id, m.point())
		}
	}

	tx.dst.publishFootprint()
}

func (w *Worker) includeOutlier(id int64, q Point) {
	if owner, ok := w.partition.Locate(q); ok && owner != w.id {
		w.footprint.include(id, q)
	}
}
