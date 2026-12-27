package golem

import (
	"errors"
	"fmt"
	"math"
	"slices"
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

type regionEdge struct {
	a, edge Point
	len2    float64
}

// Partitioner is immutable after construction. A nil layout denotes the unbounded single Worker.
type Partitioner struct {
	bounds       Bounds
	sites        []Point
	regions      []Region
	edges        [][]regionEdge
	seesBounds   []Bounds
	safeInterior []Bounds
	hasSafe      []bool
	margin       float64
	margin2      float64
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
	p := &Partitioner{
		bounds:  b,
		sites:   slices.Clone(c.Sites),
		margin:  c.WorkerFOI,
		margin2: c.WorkerFOI * c.WorkerFOI,
	}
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
	p.buildGeometryIndex()
	return p, nil
}

func (p *Partitioner) buildGeometryIndex() {
	n := len(p.regions)
	p.edges = make([][]regionEdge, n)
	p.seesBounds = make([]Bounds, n)
	p.safeInterior = make([]Bounds, n)
	p.hasSafe = make([]bool, n)
	polyBounds := make([]Bounds, n)
	// Conservative rounding pad on seesBounds so the AABB pre-check never
	// misses an exact boundary point.
	pad := p.margin*(1+1e-12) + 1e-12
	for i, r := range p.regions {
		poly := r.Polygon
		edges := make([]regionEdge, len(poly))
		minX, maxX := poly[0].X, poly[0].X
		minY, maxY := poly[0].Y, poly[0].Y
		for k, a := range poly {
			if a.X < minX {
				minX = a.X
			}
			if a.X > maxX {
				maxX = a.X
			}
			if a.Y < minY {
				minY = a.Y
			}
			if a.Y > maxY {
				maxY = a.Y
			}
			e := poly[(k+1)%len(poly)].sub(a)
			edges[k] = regionEdge{a: a, edge: e, len2: e.dot(e)}
		}
		p.edges[i] = edges
		polyBounds[i] = Bounds{Min: Point{minX, minY}, Max: Point{maxX, maxY}}
		p.seesBounds[i] = Bounds{
			Min: Point{minX - pad, minY - pad},
			Max: Point{maxX + pad, maxY + pad},
		}
	}
	// Construct and rigorously verify a conservative safe-interior rectangle
	// for each region: every point inside it is strictly owned by region i
	// and disjoint from every other peer's expanded seesBounds.
	for i := range p.regions {
		r := polyBounds[i]
		eps := max(1e-9, math.Abs(p.bounds.Max.X-p.bounds.Min.X)*1e-12, math.Abs(p.bounds.Max.Y-p.bounds.Min.Y)*1e-12)
		for j := range p.regions {
			if i == j {
				continue
			}
			sb := p.seesBounds[j]
			if r.Max.X < sb.Min.X || r.Min.X > sb.Max.X || r.Max.Y < sb.Min.Y || r.Min.Y > sb.Max.Y {
				continue
			}
			candidates := [4]Bounds{
				{Min: r.Min, Max: Point{min(r.Max.X, sb.Min.X-eps), r.Max.Y}},
				{Min: Point{max(r.Min.X, sb.Max.X+eps), r.Min.Y}, Max: r.Max},
				{Min: r.Min, Max: Point{r.Max.X, min(r.Max.Y, sb.Min.Y-eps)}},
				{Min: Point{r.Min.X, max(r.Min.Y, sb.Max.Y+eps)}, Max: r.Max},
			}
			bestArea := -1.0
			best := Bounds{}
			for _, c := range candidates {
				w := c.Max.X - c.Min.X
				h := c.Max.Y - c.Min.Y
				if w > 0 && h > 0 && w*h > bestArea {
					bestArea = w * h
					best = c
				}
			}
			r = best
			if bestArea <= 0 {
				break
			}
		}
		if p.verifySafeInterior(WorkerID(i), r) {
			p.safeInterior[i] = r
			p.hasSafe[i] = true
		}
	}
}

func (p *Partitioner) verifySafeInterior(id WorkerID, r Bounds) bool {
	if !(r.Min.X < r.Max.X && r.Min.Y < r.Max.Y) {
		return false
	}
	if !p.bounds.contains(r.Min) || !p.bounds.contains(r.Max) {
		return false
	}
	corners := [4]Point{r.Min, {r.Max.X, r.Min.Y}, r.Max, {r.Min.X, r.Max.Y}}
	site := p.sites[id]
	for _, c := range corners {
		di := c.sub(site)
		d2i := di.dot(di)
		for j, other := range p.sites {
			if WorkerID(j) == id {
				continue
			}
			dj := c.sub(other)
			if d2i >= dj.dot(dj) {
				return false
			}
		}
	}
	for j, sb := range p.seesBounds {
		if WorkerID(j) == id {
			continue
		}
		if !(r.Max.X < sb.Min.X || r.Min.X > sb.Max.X || r.Max.Y < sb.Min.Y || r.Min.Y > sb.Max.Y) {
			return false
		}
	}
	return true
}

func (p *Partitioner) isSafeInterior(id WorkerID, q Point) bool {
	if !p.hasSafe[id] {
		return false
	}
	b := p.safeInterior[id]
	return q.X >= b.Min.X && q.X <= b.Max.X && q.Y >= b.Min.Y && q.Y <= b.Max.Y
}

// Locate returns the nearest site, preferring the lower ID on an exact tie.
func (p *Partitioner) Locate(q Point) (WorkerID, bool) {
	if !q.valid() {
		return 0, false
	}
	if p == nil || len(p.sites) == 0 {
		return 0, true
	}
	if !p.bounds.contains(q) {
		return 0, false
	}
	id, best := WorkerID(0), math.Inf(1)
	for i, site := range p.sites {
		dx := q.X - site.X
		dy := q.Y - site.Y
		if d := dx*dx + dy*dy; d < best {
			id, best = WorkerID(i), d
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
	sb := p.seesBounds[id]
	if q.X < sb.Min.X || q.X > sb.Max.X || q.Y < sb.Min.Y || q.Y > sb.Max.Y {
		return false
	}
	inside := true
	for _, e := range p.edges[id] {
		vx := q.X - e.a.X
		vy := q.Y - e.a.Y
		if e.edge.X*vy-e.edge.Y*vx < 0 {
			inside = false
		}
		if e.len2 == 0 {
			continue
		}
		t := min(1.0, max(0.0, (vx*e.edge.X+vy*e.edge.Y)/e.len2))
		dx := vx - e.edge.X*t
		dy := vy - e.edge.Y*t
		if dx*dx+dy*dy <= p.margin2 {
			return true
		}
	}
	return inside
}
