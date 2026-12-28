package collisionresolv

import (
	"errors"
	"fmt"
	"math"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
)

var _ collision.WorkerBackend = (*ResolvBackend)(nil)

// NewTransferSource returns a private shape set for staging new schema colliders.
func (*ResolvBackend) NewTransferSource() collision.WorkerBackend { return New() }

// WorkerComponent returns no constraints for detection-only shapes.
func (*ResolvBackend) WorkerComponent(int64) (collision.Component, error) {
	return collision.Component{}, nil
}

// WorkerPose leaves position and orientation under gameplay control.
func (*ResolvBackend) WorkerPose(int64) (collision.Vec2, float64, bool, error) {
	return collision.Vec2{}, 0, false, nil
}

// ProjectBody captures a detached shape and its last registered position.
func (b *ResolvBackend) ProjectBody(id int64) (collision.Projection, error) {
	e, ok := b.entries[id]
	if !ok {
		return nil, nil
	}
	pos := e.shape.Position()
	shape, layer, mask, trigger := e.origShape, e.layer, e.mask, e.trigger
	return func(dst collision.Backend, filter *collision.LayerFilter) error {
		d, ok := dst.(*ResolvBackend)
		if !ok || d == nil {
			return errors.New("resolv: incompatible destination")
		}
		l, m := layer, mask
		if filter != nil {
			l, m = filter.Layer, filter.Mask
		}
		old, exists := d.entries[id]
		if exists && !old.proxy {
			return errors.New("resolv: projection would overwrite a local shape")
		}
		if !exists || old.origShape != shape || old.layer != l || old.mask != m || old.trigger != trigger {
			d.Add(id, shape, l, m, trigger)
			e := d.entries[id]
			e.proxy = true
			d.entries[id] = e
		}
		d.Update(id, pos.X, pos.Y)
		return nil
	}, nil
}

// RemoveProjection removes a remote copy only if it is still registered as one.
func (b *ResolvBackend) RemoveProjection(id int64) {
	if b.entries[id].proxy {
		b.Remove(id)
	}
}

// PrepareTransfer builds private shape copies and checks every external solid.
// Shapes remain axis-aligned. The common rigid transform moves their centres.
func (b *ResolvBackend) PrepareTransfer(dst collision.Backend, move collision.Transfer) (collision.TransferStage, error) {
	var stage collision.TransferStage
	if err := move.Validate(); err != nil {
		return stage, err
	}
	d, _ := dst.(*ResolvBackend)
	exclude := make(map[int64]bool)
	type change struct {
		old, next entry
		origin    collision.Vec2
	}
	var changes []change
	for _, m := range move.Members {
		if b == d || m.ReplaceReplica {
			exclude[m.ID] = true
		}
		e, ok := b.entries[m.ID]
		if !ok {
			continue
		}
		if e.proxy {
			return stage, fmt.Errorf("resolv: entity %d is a replica", m.ID)
		}
		if d == nil {
			return stage, fmt.Errorf("resolv: missing compatible destination for entity %d", m.ID)
		}
		pos := e.shape.Position()
		next := e
		next.shape = makeShape(e.origShape)
		if move.Teleport {
			next.shape.SetPosition(m.Position.X, m.Position.Y)
		} else {
			next.shape.SetPositionVec(pos)
		}
		if m.Filter != nil {
			next.layer, next.mask = m.Filter.Layer, m.Filter.Mask
		}
		changes = append(changes, change{e, next, collision.Vec2{X: pos.X, Y: pos.Y}})
	}
	if len(changes) == 0 {
		return stage, nil
	}
	tolerance, teleport, sameEntity := move.MaxPenetration, move.Teleport, move.SameEntity
	stage.Validate = func() error {
		for _, c := range changes {
			e := c.next
			if b.entries[e.id] != c.old || c.old.shape.Position().X != c.origin.X || c.old.shape.Position().Y != c.origin.Y {
				return fmt.Errorf("resolv: stale source entity %d", e.id)
			}
			if current, exists := d.entries[e.id]; exists && b != d && (!exclude[e.id] || !current.proxy) {
				return fmt.Errorf("resolv: occupied destination ID %d", e.id)
			}
			pos := e.shape.Position()
			existing := func(other entry, depth float64) bool {
				if teleport {
					return false
				}
				old, ok := b.entries[other.id]
				if !ok || old.trigger || old.origShape != other.origShape || old.mask&c.old.layer == 0 || c.old.mask&old.layer == 0 ||
					sameEntity != nil && !sameEntity(other.id) {
					return false
				}
				p := old.shape.Position()
				prior := penetration(c.old.origShape, old.origShape, math.Abs(c.origin.X-p.X), math.Abs(c.origin.Y-p.Y))
				return depth <= prior
			}
			if !e.trigger && !d.canPlace(e.origShape, e.layer, e.mask, pos.X, pos.Y, tolerance, exclude, existing) {
				return fmt.Errorf("resolv: obstructed 2D landing for entity %d", e.id)
			}
		}
		return nil
	}
	if err := stage.Validate(); err != nil {
		return collision.TransferStage{}, err
	}
	stage.Commit = func() {
		for _, c := range changes {
			delete(b.entries, c.old.id)
			d.entries[c.next.id] = c.next
		}
	}
	return stage, nil
}

func (b *ResolvBackend) canPlace(shape collision.Shape, layer, mask uint32, x, y, tolerance float64, exclude map[int64]bool, existing func(entry, float64) bool) bool {
	for id, v := range b.entries {
		if exclude[id] || v.trigger || v.mask&layer == 0 || mask&v.layer == 0 {
			continue
		}
		p := v.shape.Position()
		depth := penetration(shape, v.origShape, math.Abs(x-p.X), math.Abs(y-p.Y))
		if math.IsNaN(depth) || depth > tolerance && (existing == nil || !existing(v, depth)) {
			return false
		}
	}
	return true
}

// Resolv can return a zero MTV for coincident centres. Compute the exact
// separation distance for our two primitives, including full containment.
func penetration(a, b collision.Shape, dx, dy float64) float64 {
	c, circleA := a.(collision.Circle)
	d, circleB := b.(collision.Circle)
	if circleA && circleB {
		return c.R + d.R - math.Hypot(dx, dy)
	}
	if !circleA && !circleB {
		p, q := a.(collision.AABB), b.(collision.AABB)
		return min((p.W+q.W)/2-dx, (p.H+q.H)/2-dy)
	}
	if circleB {
		c, b = d, a
	}
	box := b.(collision.AABB)
	x, y := dx-box.W/2, dy-box.H/2
	return c.R - (math.Hypot(max(x, 0), max(y, 0)) + min(max(x, y), 0))
}
