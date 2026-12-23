// Package avoidance selects horizontal velocities for discs sharing a surface.
// Call Reset once per snapshot and Solve for the agents due for steering.
// A solver and its scratch belong to one simulation thread.
package avoidance

import "math"

// Vec holds a position or velocity in the ground plane.
type Vec struct{ X, Z float64 }

func (v Vec) add(w Vec) Vec     { return Vec{v.X + w.X, v.Z + w.Z} }
func (v Vec) sub(w Vec) Vec     { return Vec{v.X - w.X, v.Z - w.Z} }
func (v Vec) mul(k float64) Vec { return Vec{v.X * k, v.Z * k} }
func (v Vec) dot(w Vec) float64 { return v.X*w.X + v.Z*w.Z }
func (v Vec) perp() Vec         { return Vec{-v.Z, v.X} }
func (v Vec) limit(speed float64) Vec {
	if d := v.dot(v); d > speed*speed {
		return v.mul(speed / math.Sqrt(d))
	}
	return v
}

// Body describes one participant at snapshot time. IDs must be unique.
// A fixed body never yields. Moving bodies share corrections in inverse
// proportion to their positive priority (default 1).
type Body struct {
	ID                 int64
	Position, Velocity Vec
	Radius, Priority   float64
	Fixed              bool
}

type cell struct{ x, z int }
type entry struct {
	next int
}
type neighbor struct {
	index int
	d     float64
}
type plane struct {
	normal Vec
	offset float64
}

// Solver retains storage between frames. The zero value is ready to use.
type Solver struct {
	bodies  []Body
	heads   map[cell]int
	entries []entry
	scale   float64
	near    []neighbor
	lines   []plane
}

// Reset indexes the supplied immutable snapshot, borrowed until the next reset.
// Cell width and maximum neighbors must be positive.
func (s *Solver) Reset(bodies []Body, width float64, neighbors int) {
	if width <= 0 || neighbors < 1 {
		panic("avoidance: invalid grid dimensions")
	}
	if s.heads == nil {
		s.heads = make(map[cell]int, len(bodies))
	} else {
		clear(s.heads)
	}
	s.bodies = bodies
	s.scale = 1 / width
	if cap(s.entries) < len(bodies) {
		s.entries = make([]entry, len(bodies))
	}
	if cap(s.near) < neighbors {
		s.near = make([]neighbor, neighbors)
		s.lines = make([]plane, neighbors)
	}
	s.near = s.near[:neighbors]
	s.entries = s.entries[:len(bodies)]
	for i, b := range bodies {
		c := s.key(b.Position)
		s.entries[i] = entry{s.heads[c]}
		s.heads[c] = i + 1
	}
}

func (s *Solver) key(p Vec) cell {
	return cell{int(math.Floor(p.X * s.scale)), int(math.Floor(p.Z * s.scale))}
}

// Visit calls visit with snapshot indices within radius until it returns false.
func (s *Solver) Visit(p Vec, radius float64, visit func(int) bool) {
	lo, hi := s.key(Vec{p.X - radius, p.Z - radius}), s.key(Vec{p.X + radius, p.Z + radius})
	for x := lo.x; x <= hi.x; x++ {
		for z := lo.z; z <= hi.z; z++ {
			for j := s.heads[cell{x, z}]; j != 0; j = s.entries[j-1].next {
				d := s.bodies[j-1].Position.sub(p)
				if d.dot(d) <= radius*radius && !visit(j-1) {
					return
				}
			}
		}
	}
}

// Solve chooses the velocity closest to preferred within the speed disc and
// reciprocal velocity obstacle half planes. Range is a center distance, horizon
// and interval are seconds. Optional allow filters snapshot indices (e.g. floors).
func (s *Solver) Solve(index int, preferred Vec, speed, radius, horizon, interval float64, allow func(int) bool) Vec {
	a := s.bodies[index]
	if speed <= 0 || a.Fixed || horizon <= 0 || interval <= 0 {
		return Vec{}
	}
	n := 0
	s.Visit(a.Position, radius, func(i int) bool {
		if i == index || allow != nil && !allow(i) {
			return true
		}
		b := s.bodies[i]
		delta := b.Position.sub(a.Position)
		d := delta.dot(delta)
		j := n
		for j > 0 {
			prev := s.near[j-1]
			if prev.d < d || prev.d == d && s.bodies[prev.index].ID < b.ID {
				break
			}
			if j < len(s.near) {
				s.near[j] = prev
			}
			j--
		}
		if j < len(s.near) {
			s.near[j] = neighbor{i, d}
			n = min(n+1, len(s.near))
		}
		return true
	})
	// Break symmetric head-on approaches before both discs brake to rest.
	for _, q := range s.near[:n] {
		b := s.bodies[q.index]
		p := b.Position.sub(a.Position)
		rel := preferred.sub(b.Velocity)
		if p.dot(rel) > 0 && q.d > 1e-10 && q.d < p.dot(rel)*horizon+(a.Radius+b.Radius)*math.Sqrt(q.d) && math.Abs(p.perp().dot(rel)) < .04*speed*math.Sqrt(q.d) {
			preferred = preferred.add(p.perp().mul(.13 * speed / math.Sqrt(q.d)))
			break
		}
	}
	v := preferred.limit(speed)
	for j, near := range s.near[:n] {
		b := s.bodies[near.index]
		line := constraint(a, b, horizon, interval)
		s.lines[j] = line
		if v.dot(line.normal) >= line.offset-1e-8 {
			continue
		}
		// Project onto the new boundary and intersect with the disc and
		// previous half planes. On infeasibility keep the nearer constraints.
		base := line.normal.mul(min(speed, line.offset))
		tangent := line.normal.perp()
		extent := math.Sqrt(max(0, speed*speed-base.dot(base)))
		lo, hi := -extent, extent
		for _, l := range s.lines[:j] {
			k := l.normal.dot(tangent)
			need := l.offset - l.normal.dot(base)
			if k > 1e-8 {
				lo = max(lo, need/k)
			} else if k < -1e-8 {
				hi = min(hi, need/k)
			} else if need > 1e-8 {
				lo = 1
				hi = 0
				break
			}
		}
		if lo <= hi {
			v = base.add(tangent.mul(min(hi, max(lo, preferred.dot(tangent)))))
		}
	}
	return v
}

func priority(p float64) float64 {
	if p > 0 {
		return p
	}
	return 1
}

func constraint(a, b Body, horizon, interval float64) plane {
	p, v := b.Position.sub(a.Position), a.Velocity.sub(b.Velocity)
	r := a.Radius + b.Radius
	d2 := p.dot(p)
	if d2 < 1e-12 {
		// Opposite, stable directions even when both centers and velocities coincide.
		p = Vec{X: 1e-5}
		if a.ID > b.ID {
			p.X = -p.X
		}
		d2 = p.dot(p)
	}
	t := horizon
	if d2 <= r*r {
		t = max(interval, .12)
	}
	w := v.sub(p.mul(1 / t))
	dot := w.dot(p)
	var normal Vec
	var change float64
	if d2 <= r*r || dot < 0 && dot*dot > r*r*w.dot(w) {
		// Nearest point on the cut-off circle.
		length := math.Sqrt(w.dot(w))
		if length < 1e-9 {
			normal = p.mul(-1 / math.Sqrt(d2))
		} else {
			normal = w.mul(1 / length)
		}
		change = r/t - length
	} else {
		// Project onto a tangent of the velocity obstacle cone.
		side := math.Sqrt(max(0, d2-r*r))
		if p.perp().dot(v) < 0 {
			side = -side
		}
		normal = p.perp().mul(side).sub(p.mul(r)).mul(1 / d2)
		change = -v.dot(normal)
	}
	share := 1.0
	if !b.Fixed {
		share = priority(b.Priority) / (priority(a.Priority) + priority(b.Priority))
	}
	return plane{normal, a.Velocity.dot(normal) + share*change}
}
