package golem

import (
	"errors"
	"fmt"

	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// A stale replica must not authorize penetration of a replacement entity
// that happens to have the same ID and shape.
func (tx *workerTransfer) sameEntity(id int64) bool {
	a, left := tx.src.contactIdentity(id)
	b, right := tx.dst.contactIdentity(id)
	return left && right && a == b
}

// The legacy detector is independent of the physics3d world. Its boxes are
// axis-aligned and its shapes have no body handles or orientation channel.
func prepareLegacyCollision(tx *workerTransfer) (transferStage, error) {
	src := tx.src
	if src.space0.collision3D == nil && src.space0.layers3D == nil && tx.dst.space0.layers3D == nil {
		return transferStage{}, nil
	}
	var moves []func()
	for _, m := range tx.members {
		legacy, err := src.planColliderAdd(&src.space0, m.entity)
		if err != nil {
			return transferStage{}, err
		}
		if err := tx.prepareDetector(m, legacy, &moves); err != nil {
			return transferStage{}, err
		}
	}
	return transferStage{commit: func() {
		for _, move := range moves {
			move()
		}
	}}, nil
}

func (tx *workerTransfer) prepareDetector(m transferMember, legacy colliderAdd, moves *[]func()) error {
	src, dst := &tx.src.space0, &tx.dst.space0
	id := m.id
	shape, trigger := legacy.shape3D, legacy.trig3D
	var layer, mask uint32
	from, to := src.collision3D, dst.collision3D
	if !legacy.add3D && src.layers3D == nil && dst.layers3D != nil {
		if provider, ok := m.entity.(ColliderProvider3D); ok {
			shape, legacy.layer3D, trigger = provider.Collider3D()
			legacy.add3D = true
		}
	}
	if legacy.add3D {
		if !dst.layers3D.Bound() {
			return p.ErrUnsupported
		}
		var ok bool
		layer, mask, ok = dst.layers3D.Lookup(legacy.layer3D)
		if !ok {
			return p.ErrUnsupported
		}
		if src.layers3D != nil {
			from = src.layers3D.Backend()
		}
		to = dst.layers3D.Backend()
	} else if b, ok := from.(interface {
		ShapeFor(int64) (CollisionShape3D, uint32, uint32, bool, bool)
	}); ok {
		shape, layer, mask, trigger, _ = b.ShapeFor(id)
	}
	if shape == nil {
		return nil
	}
	if to == nil {
		return p.ErrUnsupported
	}
	if !trigger {
		pos := collision3d.Vec3{X: float64(m.to.Position.X), Y: float64(m.to.Position.Y), Z: float64(m.to.Position.Z)}
		origin, _ := from.(*collision3d.SimpleBackend)
		if b, ok := to.(*collision3d.SimpleBackend); ok && !tx.teleport && origin != nil {
			if !b.CanTransfer(origin, id, shape, layer, mask, pos, tx.exclude, tx.sameEntity) {
				return fmt.Errorf("golem: obstructed 3D crossing for entity %d", id)
			}
		} else if b, ok := to.(interface {
			CanPlace(CollisionShape3D, uint32, uint32, collision3d.Vec3, float64, map[int64]bool) bool
		}); ok {
			if !b.CanPlace(shape, layer, mask, pos, float64(tx.placement.MaxPenetration), tx.exclude) {
				return fmt.Errorf("golem: obstructed 3D landing for entity %d", id)
			}
		} else if b, ok := from.(interface {
			LandingTest(int64) func(collision3d.Backend, collision3d.Vec3, float64) bool
		}); ok && len(tx.members) == 1 {
			if test := b.LandingTest(id); test != nil && !test(to, pos, float64(tx.placement.MaxPenetration)) {
				return errors.New("golem: obstructed 3D teleport")
			}
		} else {
			return p.ErrUnsupported
		}
	}
	if src != dst {
		*moves = append(*moves, func() {
			if from != nil {
				from.Remove(id)
			}
			to.Add(id, shape, layer, mask, trigger)
			to.Update(id, float64(m.to.Position.X), float64(m.to.Position.Y), float64(m.to.Position.Z))
		})
	}
	return nil
}
