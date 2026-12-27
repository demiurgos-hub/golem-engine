package golem

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/interest"
)

// Point is a horizontal world coordinate (XY in 2D and XZ in 3D).
type Point struct{ X, Y float64 }

// Bounds is the closed rectangle containing the playable map.
type Bounds struct{ Min, Max Point }

// WorkerID is the stable zero-based site index within a Server.
type WorkerID int

// PartitionConfig describes a fixed Voronoi layout. WorkerFOI includes the client exit margin.
type PartitionConfig struct {
	Bounds    Bounds
	Sites     []Point
	WorkerFOI float64
	// Connect selects a site for a new session before its first gameplay callback.
	// It runs on a network goroutine. If nil, sessions are assigned round robin.
	Connect func(*Session) WorkerID
}

// Region describes a clipped Voronoi cell in world coordinates.
type Region struct {
	ID         WorkerID
	Site       Point
	Polygon    []Point
	Neighbours []WorkerID
}

// Partitioner is immutable after construction. A nil layout denotes the unbounded single Worker.
type Partitioner struct {
	bounds  Bounds
	regions []Region
	views   []interest.Rect // each region's extent plus margin, rounded outwards
	margin  float64
}

func (a Point) sub(b Point) Point   { return Point{a.X - b.X, a.Y - b.Y} }
func (a Point) dot(b Point) float64 { return a.X*b.X + a.Y*b.Y }
func (a Point) valid() bool {
	return !math.IsNaN(a.X) && !math.IsNaN(a.Y) && !math.IsInf(a.X, 0) && !math.IsInf(a.Y, 0)
}
func (b Bounds) contains(a Point) bool {
	return a.X >= b.Min.X && a.X <= b.Max.X && a.Y >= b.Min.Y && a.Y <= b.Max.Y
}

func newPartitioner(c PartitionConfig) (*Partitioner, error) {
	b := c.Bounds
	extent := b.Max.sub(b.Min)
	if !b.Min.valid() || !b.Max.valid() || b.Min.X >= b.Max.X || b.Min.Y >= b.Max.Y ||
		len(c.Sites) == 0 || !(c.WorkerFOI >= 0) || math.IsInf(c.WorkerFOI, 0) || math.IsInf(extent.dot(extent), 0) {
		return nil, errors.New("golem: invalid partition bounds, sites or WorkerFOI")
	}
	p := &Partitioner{bounds: b, margin: c.WorkerFOI}
	seen := make(map[Point]bool)
	for i, a := range c.Sites {
		if !b.contains(a) || seen[a] {
			return nil, fmt.Errorf("golem: invalid or duplicate site %d", i)
		}
		seen[a] = true
		r := Region{ID: WorkerID(i), Site: a, Polygon: []Point{b.Min, {b.Max.X, b.Min.Y}, b.Max, {b.Min.X, b.Max.Y}}}
		for j, d := range c.Sites {
			if i == j {
				continue
			}
			// Clip against the perpendicular bisector, retaining the site's half-plane.
			n := d.sub(a)
			dist := func(v Point) float64 { return v.sub(a).dot(n) - n.dot(n)*.5 }
			var out []Point
			for k, x := range r.Polygon {
				y := r.Polygon[(k+1)%len(r.Polygon)]
				u, v := dist(x), dist(y)
				if u <= 0 {
					out = append(out, x)
				}
				if (u < 0 && v > 0) || (u > 0 && v < 0) {
					t := u / (u - v)
					out = append(out, Point{x.X + (y.X-x.X)*t, x.Y + (y.Y-x.Y)*t})
				}
			}
			r.Polygon = out
		}
		if len(r.Polygon) < 3 {
			return nil, fmt.Errorf("golem: degenerate region %d", i)
		}
		for j, d := range c.Sites {
			if i == j {
				continue
			}
			n := d.sub(a)
			closeToEdge := func(v Point) bool { return math.Abs(v.sub(a).dot(n)-.5*n.dot(n)) <= 1e-10*n.dot(n) }
			for k, x := range r.Polygon {
				y := r.Polygon[(k+1)%len(r.Polygon)]
				if x != y && closeToEdge(x) && closeToEdge(y) {
					r.Neighbours = append(r.Neighbours, WorkerID(j))
					break
				}
			}
		}
		p.regions = append(p.regions, r)
	}
	pad := c.WorkerFOI + 1e-9*(c.WorkerFOI+math.Abs(b.Min.X)+math.Abs(b.Min.Y)+math.Abs(b.Max.X)+math.Abs(b.Max.Y))
	for _, r := range p.regions {
		v := r.extent()
		p.views = append(p.views, interest.Rect{MinX: v.MinX - pad, MinY: v.MinY - pad, MaxX: v.MaxX + pad, MaxY: v.MaxY + pad})
	}
	return p, nil
}

func (r Region) extent() interest.Rect {
	v := interest.Rect{MinX: r.Site.X, MinY: r.Site.Y, MaxX: r.Site.X, MaxY: r.Site.Y}
	for _, q := range r.Polygon {
		v.MinX, v.MaxX = min(v.MinX, q.X), max(v.MaxX, q.X)
		v.MinY, v.MaxY = min(v.MinY, q.Y), max(v.MaxY, q.Y)
	}
	return v
}

// reach returns the positions that need no other Worker. A point inside the
// region's extent and outside every peer's view has this region as its nearest
// site. The remainder is conservative and needs the exact tests.
func (p *Partitioner) reach(id WorkerID) interest.Reach {
	own := p.regions[id].extent()
	r := interest.Reach{Own: own}
	for i, v := range p.views {
		if WorkerID(i) != id && v.MinX <= own.MaxX && v.MaxX >= own.MinX && v.MinY <= own.MaxY && v.MaxY >= own.MinY {
			r.Peers = append(r.Peers, v)
		}
	}
	return r
}

// Locate returns the nearest site, preferring the lower ID on an exact tie.
func (p *Partitioner) Locate(q Point) (WorkerID, bool) {
	if !q.valid() {
		return 0, false
	}
	if p == nil || len(p.regions) == 0 {
		return 0, true
	}
	if !p.bounds.contains(q) {
		return 0, false
	}
	id, best := WorkerID(0), math.Inf(1)
	for _, r := range p.regions {
		v := q.sub(r.Site)
		if d := v.dot(v); d < best {
			id, best = r.ID, d
		}
	}
	return id, true
}

// Version identifies the current immutable layout.
func (p *Partitioner) Version() uint64 { return 1 }

// Region returns an owned copy of this Worker's polygon and edge neighbours.
func (w *Worker) Region() Region {
	if w.partition == nil {
		return Region{}
	}
	r := w.partition.regions[w.id]
	r.Polygon = slices.Clone(r.Polygon)
	r.Neighbours = slices.Clone(r.Neighbours)
	return r
}

func (p *Partitioner) sees(id WorkerID, q Point) bool {
	if v := &p.views[id]; q.X < v.MinX || q.X > v.MaxX || q.Y < v.MinY || q.Y > v.MaxY {
		return false
	}
	poly := p.regions[id].Polygon
	inside := true
	for i, a := range poly {
		edge, v := poly[(i+1)%len(poly)].sub(a), q.sub(a)
		if edge.X*v.Y-edge.Y*v.X < 0 {
			inside = false
		}
		if edge.dot(edge) == 0 {
			continue
		}
		t := min(1.0, max(0.0, v.dot(edge)/edge.dot(edge)))
		d := v.sub(Point{edge.X * t, edge.Y * t})
		if d.dot(d) <= p.margin*p.margin {
			return true
		}
	}
	return inside
}
