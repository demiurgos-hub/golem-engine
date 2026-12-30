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

type overlapWitness struct {
	shape collision.Shape
	depth float64
}
type registration struct {
	id          int64
	shape       collision.Shape
	layer, mask uint32
	trigger     bool
	position    collision.Vec2
	prior       map[int64]overlapWitness
}
type migrationImage []registration

// ExportMigration snapshots exact source contacts. Detection-only originals
// remain in place as the return reservation until settlement.
func (b *ResolvBackend) ExportMigration(members []collision.TransferMember, observe func(int64)) (collision.MigrationImage, collision.Parking, error) {
	var im migrationImage
	var parked []entry
	for _, m := range members {
		e, ok := b.entries[m.ID]
		if !ok {
			continue
		}
		if e.proxy {
			return nil, collision.Parking{}, fmt.Errorf("resolv: entity %d is a replica", m.ID)
		}
		pos := e.shape.Position()
		r := registration{id: e.id, shape: e.origShape, layer: e.layer, mask: e.mask, trigger: e.trigger, position: collision.Vec2{X: pos.X, Y: pos.Y}}
		if !e.trigger {
			for id, other := range b.entries {
				if id == e.id || other.trigger || e.mask&other.layer == 0 || other.mask&e.layer == 0 {
					continue
				}
				q := other.shape.Position()
				depth := penetration(e.origShape, other.origShape, math.Abs(pos.X-q.X), math.Abs(pos.Y-q.Y))
				if depth <= 0 {
					continue
				}
				if observe != nil {
					observe(id)
				}
				if r.prior == nil {
					r.prior = make(map[int64]overlapWitness)
				}
				r.prior[id] = overlapWitness{other.origShape, depth}
			}
		}
		im = append(im, r)
		parked = append(parked, e)
	}
	if len(im) == 0 {
		return nil, collision.Parking{}, nil
	}
	return im, collision.Parking{
		Suspend: func() error {
			for i, e := range parked {
				p := e.shape.Position()
				if b.entries[e.id] != e || p.X != im[i].position.X || p.Y != im[i].position.Y {
					return fmt.Errorf("resolv: stale source entity %d", e.id)
				}
			}
			return nil
		},
		Resume: func() {},
		Retire: func() {
			for _, e := range parked {
				if b.entries[e.id] == e {
					delete(b.entries, e.id)
				}
			}
		},
	}, nil
}

// PrepareLocal stages an in-place teleport without exporting a live backend.
func (b *ResolvBackend) PrepareLocal(move collision.Transfer) (collision.TransferStage, error) {
	image, park, err := b.ExportMigration(move.Members, nil)
	if err != nil || image == nil {
		return collision.TransferStage{}, err
	}
	stage, err := image.(migrationImage).stage(b, move, true)
	if err != nil {
		return collision.TransferStage{}, err
	}
	validate, commit := stage.Validate, stage.Commit
	stage.Validate = func() error {
		if err := park.Suspend(); err != nil {
			return err
		}
		return validate()
	}
	stage.Commit = func() { park.Retire(); commit() }
	return stage, nil
}

// Stage validates and prepares the shape set on the destination tick.
func (im migrationImage) Stage(dst collision.Backend, move collision.Transfer) (collision.TransferStage, error) {
	return im.stage(dst, move, false)
}
func (im migrationImage) stage(dst collision.Backend, move collision.Transfer, local bool) (collision.TransferStage, error) {
	var stage collision.TransferStage
	if err := move.Validate(); err != nil {
		return stage, err
	}
	d, _ := dst.(*ResolvBackend)
	if d == nil {
		return stage, errors.New("resolv: missing compatible destination")
	}
	exclude := make(map[int64]bool)
	members := make(map[int64]collision.TransferMember)
	for _, m := range move.Members {
		members[m.ID] = m
		if local || m.ReplaceReplica {
			exclude[m.ID] = true
		}
	}
	changes := make([]entry, len(im))
	for i, r := range im {
		m, ok := members[r.id]
		if !ok {
			return stage, errors.New("resolv: incomplete group")
		}
		next := entry{id: r.id, origShape: r.shape, shape: makeShape(r.shape), layer: r.layer, mask: r.mask, trigger: r.trigger}
		pos := r.position
		if move.Teleport {
			pos = m.Position
		}
		next.shape.SetPosition(pos.X, pos.Y)
		if m.Filter != nil {
			next.layer, next.mask = m.Filter.Layer, m.Filter.Mask
		}
		changes[i] = next
	}
	stage.Validate = func() error {
		for i, e := range changes {
			if current, exists := d.entries[e.id]; exists && !local && (!exclude[e.id] || !current.proxy) {
				return fmt.Errorf("resolv: occupied destination ID %d", e.id)
			}
			pos := e.shape.Position()
			existing := func(other entry, depth float64) bool {
				prior, ok := im[i].prior[other.id]
				return !move.Teleport && ok && prior.shape == other.origShape && depth <= prior.depth && (move.SameEntity == nil || move.SameEntity(other.id))
			}
			if !e.trigger && !d.canPlace(e.origShape, e.layer, e.mask, pos.X, pos.Y, move.MaxPenetration, exclude, existing) {
				return fmt.Errorf("resolv: obstructed 2D landing for entity %d", e.id)
			}
		}
		return nil
	}
	if err := stage.Validate(); err != nil {
		return collision.TransferStage{}, err
	}
	stage.Commit = func() {
		for _, next := range changes {
			d.entries[next.id] = next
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
