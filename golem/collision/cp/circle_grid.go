package collisioncp

import (
	"math"

	"github.com/demiurgos-hub/golem-engine/golem/collision/internal/querygeom"
	cp "github.com/jakecoffman/cp/v2"
)

// A query-only scene with many kinematic circles does not need Chipmunk's
// pair cache on every movement. Keep its dirty list intact: the first other
// query can still reindex it. Once the space is exposed or stepped we can
// no longer infer every shape's position and filter from Add and Update.
type circleGrid struct {
	disabled    bool
	inv, radius float64
	buckets     map[circleCell][]*circleItem
}

type circleCell struct{ x, y int }
type circleItem struct {
	id     int64
	x, y   float64
	shape  querygeom.Primitive
	filter cp.ShapeFilter
	cell   circleCell
	index  int
	placed bool
}

func (g *circleGrid) disable() {
	g.disabled = true
	g.buckets = nil
}

func (g *circleGrid) add(id int64, radius, x, y float64, filter cp.ShapeFilter) *circleItem {
	if g.disabled {
		return nil
	}
	if !(radius > 0) || math.IsInf(radius, 0) {
		g.disable()
		return nil
	}
	if g.buckets == nil {
		g.inv = 1 / (16 * radius)
		g.buckets = make(map[circleCell][]*circleItem)
	}
	g.radius = max(g.radius, radius)
	p := &circleItem{id: id, shape: querygeom.Circle(radius), filter: filter, index: -1}
	g.update(p, x, y)
	return p
}

func (g *circleGrid) remove(p *circleItem) {
	if g.disabled || p == nil || p.index < 0 {
		return
	}
	list := g.buckets[p.cell]
	last := len(list) - 1
	list[p.index] = list[last]
	list[p.index].index = p.index
	list[last] = nil
	if last == 0 {
		delete(g.buckets, p.cell)
	} else {
		g.buckets[p.cell] = list[:last]
	}
	p.index = -1
}

func (g *circleGrid) update(p *circleItem, x, y float64) {
	if g.disabled || p == nil {
		return
	}
	p.x, p.y = x, y
	key := circleCell{int(math.Floor(x * g.inv)), int(math.Floor(y * g.inv))}
	if p.index >= 0 && key == p.cell {
		return
	}
	g.remove(p)
	list := g.buckets[key]
	p.cell, p.index = key, len(list)
	g.buckets[key] = append(list, p)
}

func (g *circleGrid) overlap(x, y, r float64, mask uint32) ([]int64, bool) {
	if g.disabled || g.buckets == nil || !(r >= 0) {
		return nil, false
	}
	// Limit both cell arithmetic and traversal. Very large or degenerate
	// queries use the regular BBQuery.
	reach := r + g.radius
	if !(reach*g.inv <= 16 && math.Abs(x*g.inv) < 1<<29 && math.Abs(y*g.inv) < 1<<29) {
		return nil, false
	}
	filter := cp.NewShapeFilter(cp.NO_GROUP, cp.ALL_CATEGORIES, uint(mask))
	var out []int64
	minX, maxX := int(math.Floor((x-reach)*g.inv)), int(math.Floor((x+reach)*g.inv))
	minY, maxY := int(math.Floor((y-reach)*g.inv)), int(math.Floor((y+reach)*g.inv))
	for i := minX; i <= maxX; i++ {
		for j := minY; j <= maxY; j++ {
			for _, p := range g.buckets[circleCell{i, j}] {
				if !filter.Reject(p.filter) && querygeom.OverlapCircle(x, y, r, p.x, p.y, p.shape) {
					out = append(out, p.id)
				}
			}
		}
	}
	return out, true
}
