package golem

import (
	"fmt"

	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

type workerDetector interface {
	collision3d.Backend
	CaptureRetirement(int64) func()
	ShapeFor(int64) (collision3d.Shape, uint32, uint32, bool, bool)
	CaptureOverlaps(int64, collision3d.Vec3) collision3d.Overlaps
	CanTransfer(collision3d.Overlaps, int64, collision3d.Shape, uint32, uint32, collision3d.Vec3, map[int64]bool, func(int64) bool) bool
	CanPlace(collision3d.Shape, uint32, uint32, collision3d.Vec3, float64, map[int64]bool) bool
}
type detectorRecord struct {
	shape           collision3d.Shape
	name            string
	layer, mask     uint32
	trigger, schema bool
	prior           collision3d.Overlaps
}

func (d *transferPayload) observe(id int64) {
	key, ok := d.tx.src.contactIdentity(id)
	if !ok {
		return
	}
	if d.witnesses == nil {
		d.witnesses = make(map[int64]contactIdentity)
	}
	d.witnesses[id] = key
}
func (d *transferPayload) sameEntity(id int64) bool {
	prior, ok := d.witnesses[id]
	now, live := d.tx.dst.contactIdentity(id)
	return ok && live && prior == now
}

func (w *Worker) detector() collision3d.Backend {
	if b := w.space0.collision3D; b != nil {
		return b
	}
	if l := w.space0.layers3D; l != nil {
		return l.Backend()
	}
	return nil
}
func detectorPosition(m transferMember) collision3d.Vec3 {
	v := m.to.Position
	return collision3d.Vec3{X: float64(v.X), Y: float64(v.Y), Z: float64(v.Z)}
}

func (d *transferPayload) exportDetectors() ([]func(), error) {
	tx := d.tx
	w := tx.src
	from := w.detector()
	if from == nil {
		return nil, nil
	}
	var retire []func()
	d.detector = make([]detectorRecord, len(tx.members))
	for i, k := range tx.members {
		r := &d.detector[i]
		legacy, err := w.planColliderAdd(&w.space0, k.entity)
		if err != nil {
			return nil, err
		}
		if legacy.add3D {
			r.shape, r.name, r.trigger, r.schema = legacy.shape3D, legacy.layer3D, legacy.trig3D, true
		} else if b, ok := from.(interface {
			ShapeFor(int64) (CollisionShape3D, uint32, uint32, bool, bool)
		}); ok {
			r.shape, r.layer, r.mask, r.trigger, _ = b.ShapeFor(k.id)
		}
		if r.shape == nil {
			continue
		}
		if !tx.teleport {
			b, ok := from.(workerDetector)
			if !ok {
				return nil, p.ErrUnsupported
			}
			r.prior = b.CaptureOverlaps(k.id, detectorPosition(k))
			for id := range r.prior {
				d.observe(id)
			}
		}
		if tx.src != tx.dst {
			b, ok := from.(workerDetector)
			if !ok {
				return nil, p.ErrUnsupported
			}
			retire = append(retire, b.CaptureRetirement(k.id))
		}
	}
	return retire, nil
}

func (d *transferPayload) stageDetectors() (transferStage, error) {
	tx := d.tx
	dst := tx.dst
	if d.detector == nil && dst.space0.layers3D == nil {
		return transferStage{}, nil
	}
	var moves []func()
	for i, k := range tx.members {
		var r detectorRecord
		if d.detector != nil {
			r = d.detector[i]
		}
		if !r.schema && dst.space0.layers3D != nil {
			if provider, ok := k.entity.(ColliderProvider3D); ok {
				r.shape, r.name, r.trigger = provider.Collider3D()
				r.schema = true
			}
		}
		if r.shape == nil {
			continue
		}
		to := dst.detector()
		if r.schema {
			l := dst.space0.layers3D
			if l == nil || !l.Bound() {
				return transferStage{}, p.ErrUnsupported
			}
			var ok bool
			r.layer, r.mask, ok = l.Lookup(r.name)
			if !ok {
				return transferStage{}, p.ErrUnsupported
			}
			to = l.Backend()
		}
		if to == nil {
			return transferStage{}, p.ErrUnsupported
		}
		pos := detectorPosition(k)
		if !r.trigger {
			var clear bool
			if b, ok := to.(workerDetector); ok && !tx.teleport {
				clear = b.CanTransfer(r.prior, k.id, r.shape, r.layer, r.mask, pos, tx.exclude, d.sameEntity)
			} else if b, ok := to.(interface {
				CanPlace(CollisionShape3D, uint32, uint32, collision3d.Vec3, float64, map[int64]bool) bool
			}); ok {
				clear = b.CanPlace(r.shape, r.layer, r.mask, pos, float64(tx.placement.MaxPenetration), tx.exclude)
			} else if b, ok := to.(interface {
				LandingTest(int64) func(collision3d.Backend, collision3d.Vec3, float64) bool
			}); ok && tx.src == dst && len(tx.members) == 1 {
				probe := b.LandingTest(k.id)
				clear = probe == nil || probe(to, pos, float64(tx.placement.MaxPenetration))
			} else {
				return transferStage{}, p.ErrUnsupported
			}
			if !clear {
				return transferStage{}, fmt.Errorf("golem: obstructed 3D landing for entity %d", k.id)
			}
		}
		if tx.src != dst {
			moves = append(moves, func() { to.Add(k.id, r.shape, r.layer, r.mask, r.trigger); to.Update(k.id, pos.X, pos.Y, pos.Z) })
		}
	}
	return transferStage{commit: func() {
		for _, move := range moves {
			move()
		}
	}}, nil
}

func prepareLegacyCollision(tx *workerTransfer) (transferStage, error) {
	d := &transferPayload{tx: tx}
	if _, err := d.exportDetectors(); err != nil {
		return transferStage{}, err
	}
	return d.stageDetectors()
}
