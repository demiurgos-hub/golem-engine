package golem

import (
	"errors"
	"fmt"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// The legacy detector is independent of the physics3d world. Its boxes are
// axis-aligned and its shapes have no body handles or orientation channel.
func prepareLegacyCollision(tx *workerTransfer) (transferStage, error) {
	src := tx.src
	if src.space0.collision3D == nil && src.space0.layers3D == nil &&
		(transfer2D.prepare != nil || src.space0.collision == nil && src.space0.layers == nil) {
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
		if transfer2D.prepare == nil {
			if err := tx.preparePlanar(m, legacy, &moves); err != nil {
				return transferStage{}, err
			}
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
	if legacy.add3D {
		if !dst.layers3D.Bound() {
			return p.ErrUnsupported
		}
		var ok bool
		layer, mask, ok = dst.layers3D.Lookup(legacy.layer3D)
		if !ok {
			return p.ErrUnsupported
		}
		from, to = src.layers3D.Backend(), dst.layers3D.Backend()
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
		if b, ok := to.(interface {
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
			from.Remove(id)
			to.Add(id, shape, layer, mask, trigger)
		})
	}
	return nil
}

// Older single-body adapters cannot safely reconstruct a jointed assembly.
func (tx *workerTransfer) preparePlanar(m transferMember, legacy colliderAdd, moves *[]func()) error {
	src, dst := &tx.src.space0, &tx.dst.space0
	id := m.id
	c := physicalCopy{legacy: legacy}
	c.legacy.add3D = false
	if b, ok := src.collision.(interface {
		ShapeFor(int64) (CollisionShape, uint32, uint32, bool, bool)
	}); ok && !legacy.add2D {
		c.shape, c.layer, c.mask, c.trigger, _ = b.ShapeFor(id)
	}
	if b, ok := src.collision.(mobile2D); ok {
		c.planar, _ = b.CaptureBody(id)
	}
	if c.shape == nil && c.planar == nil && !legacy.add2D {
		return nil
	}
	if len(tx.members) > 1 {
		return p.ErrUnsupported
	}
	if err := tx.dst.checkBody(&c); err != nil {
		return err
	}
	x, y := float64(m.to.Position.X), float64(m.to.Position.Y)
	if tx.teleport {
		if b, ok := src.collision.(interface {
			LandingTest(int64) func(collision.Backend, float64, float64, float64) bool
		}); ok {
			if test := b.LandingTest(id); test != nil && !test(dst.collision, x, y, float64(tx.placement.MaxPenetration)) {
				return errors.New("golem: obstructed 2D teleport")
			}
		}
	}
	*moves = append(*moves, func() {
		if src != dst {
			if legacy.add2D {
				src.layers.Remove(id)
			} else {
				src.collision.Remove(id)
			}
			tx.dst.addShapes(id, &c)
			if c.planar != nil {
				c.planar(dst.collision)
			}
		}
		if tx.teleport && c.planar != nil {
			dst.collision.(mobile2D).TeleportBody(id, x, y)
		}
	})
	return nil
}

// This compatibility path is used only without an assembly adapter. Refuse
// unsupported multi-body work before touching the destination world.
func prepareFallbackPhysics(tx *workerTransfer) (transferStage, error) {
	src, dst := tx.src, tx.dst
	ps := src.physics
	if transfer3D.prepare != nil || ps == nil {
		return transferStage{}, nil
	}
	for _, m := range tx.members {
		a := ps.agents[m.id]
		if a == nil {
			continue
		}
		if len(tx.members) > 1 || ps.geometryOwns(a.body) {
			return transferStage{}, p.ErrUnsupported
		}
		if src == dst {
			if !m.to.Valid() {
				return transferStage{}, p.ErrInvalid
			}
			if err := ps.world.Synchronize(); err != nil {
				return transferStage{}, err
			}
			pose := m.to.Compose(a.localAnchor.Inverse())
			if err := ps.validatePlacement(a.body, pose, tx.placement); err != nil {
				return transferStage{}, err
			}
			return transferStage{commit: func() {
				if err := ps.commitTeleportBody(m.id, a, pose); err != nil {
					src.fault = err
				}
			}}, nil
		}
		if !tx.teleport && ps.trajectories[m.id].active() {
			return transferStage{}, p.ErrBusy
		}
		world, ok := ps.world.(transferWorld)
		if !ok {
			return transferStage{}, p.ErrUnsupported
		}
		if err := ps.world.Synchronize(); err != nil {
			return transferStage{}, err
		}
		body, colliders, shapes, err := world.CaptureBody(a.body)
		if err != nil {
			return transferStage{}, err
		}
		c := &physicalCopy{body: &bodyImage{body, colliders, shapes}}
		if err = dst.checkBody(c); err != nil {
			return transferStage{}, err
		}
		old := dst.replicas[m.id]
		restore := func() error {
			if old != nil {
				return dst.correctBody(old)
			}
			return nil
		}
		if old != nil {
			if err = dst.removeCopy(m.id, old); err != nil {
				dst.fault = err
				return transferStage{}, err
			}
		}
		var target *TeleportTarget
		if tx.teleport {
			target = &TeleportTarget{Position: m.to.Position, Rotation: m.to.Rotation, Placement: tx.placement}
		}
		next, err := dst.prepareBody(c, a, target)
		if err != nil {
			cleanup := restore()
			if cleanup != nil {
				dst.fault = cleanup
			}
			return transferStage{}, errors.Join(err, cleanup)
		}
		return transferStage{
			rollback: func() error {
				return errors.Join(dst.physics.world.DestroyBody(next.body, p.Deleted), dst.physics.world.Synchronize(), restore())
			},
			commit: func() {
				if err := ps.detach(m.id, p.Teleported); err != nil {
					src.fault = err
					return
				}
				ps.retire(a.body)
				if err := synchronizeRetired("Worker transfer", []*physicsService{ps}); err != nil {
					src.fault = err
				}
				dst.physics.agents[m.id] = next
				dst.physics.bodies[next.body] = m.id
			},
		}, nil
	}
	return transferStage{}, nil
}
