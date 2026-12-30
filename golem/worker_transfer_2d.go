package golem

import (
	"errors"
	"fmt"
	"log"
	"math"
	"sync/atomic"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func (w *Worker) backend2D() collision.Backend {
	if b := w.space0.collision; b != nil {
		return b
	}
	return w.space0.layers.Backend()
}

func component2D(w *Worker, id int64) (physicalComponent, error) {
	b, ok := w.backend2D().(collision.WorkerBackend)
	if !ok {
		return physicalComponent{}, nil
	}
	g, err := b.WorkerComponent(id)
	if err != nil {
		return physicalComponent{}, fmt.Errorf("golem: Worker %d entity %d: %w", w.id, id, err)
	}
	return physicalComponent{ids: g.IDs, jointed: g.Jointed, anchored: g.Anchored}, nil
}

func planarRotation(angle float64) p.Quat {
	s, c := math.Sincos(angle / 2)
	return p.Quat{Z: float32(s), W: float32(c)}
}

func pose2D(w *Worker, id int64) (p.Pose, bool, error) {
	b, ok := w.backend2D().(collision.WorkerBackend)
	if !ok {
		return p.Pose{}, false, nil
	}
	pos, angle, found, err := b.WorkerPose(id)
	if err != nil || !found {
		return p.Pose{}, false, err
	}
	return p.Pose{Position: p.Vec3{X: float32(pos.X), Y: float32(pos.Y)}, Rotation: planarRotation(angle)}, true, nil
}

func readBackRotation2D(b collision.Backend, e Entity, id int64) {
	writer, ok := e.(AuthorityRotation)
	if !ok {
		return
	}
	if backend, ok := b.(collision.WorkerBackend); ok {
		if _, angle, found, err := backend.WorkerPose(id); found && err == nil {
			writer.SetAuthorityRotation(planarRotation(angle))
		}
	}
}

func (w *Worker) layerFilter2D(layer string) (*collision.LayerFilter, error) {
	l := w.space0.layers
	bit, mask, ok := l.Lookup(layer)
	if !ok || !l.Bound() || !sameService(w.backend2D(), l.Backend()) {
		return nil, fmt.Errorf("golem: Worker %d needs a matching bound 2D layer %q: %w", w.id, layer, p.ErrUnsupported)
	}
	return &collision.LayerFilter{Layer: bit, Mask: mask}, nil
}

func prepareTransfer2D(tx *workerTransfer) (transferStage, error) {
	src, dst := tx.src, tx.dst
	from := src.backend2D()
	if from == nil && dst.space0.layers == nil {
		return transferStage{}, nil
	}
	b, ok := from.(collision.WorkerBackend)
	if from != nil && !ok {
		if !src.Partitioned() && tx.teleport && len(tx.members) == 1 {
			// A legacy local backend needs only its original placement and
			// teleport hooks. finishServices updates entity-driven shapes.
			m := tx.members[0]
			x, y := float64(m.to.Position.X), float64(m.to.Position.Y)
			if probe, ok := from.(interface {
				LandingTest(int64) func(collision.Backend, float64, float64, float64) bool
			}); ok {
				if test := probe.LandingTest(m.id); test != nil && !test(from, x, y, float64(tx.placement.MaxPenetration)) {
					return transferStage{}, fmt.Errorf("golem: obstructed 2D landing for entity %d", m.id)
				}
			}
			if mobile, ok := from.(interface{ TeleportBody(int64, float64, float64) }); ok {
				return transferStage{commit: func() { mobile.TeleportBody(m.id, x, y) }}, nil
			}
			return transferStage{}, nil
		}
		return transferStage{}, src.validateBackend(from)
	}
	d := &transferPayload{tx: tx, layers: src.space0.layers != nil}
	return d.stagePlanar(b)
}

func (d *transferPayload) exportPlanar() (collision.Parking, error) {
	tx := d.tx
	w := tx.src
	var empty collision.Parking
	b := w.backend2D()
	if b == nil {
		return empty, nil
	}
	backend, ok := b.(collision.MigrationBackend)
	if !ok {
		return empty, w.validateBackend(b)
	}
	d.layers = w.space0.layers != nil
	members := make([]collision.TransferMember, len(tx.members))
	for i, k := range tx.members {
		members[i].ID = k.id
		if provider, ok := k.entity.(ColliderProvider); ok {
			if d.layers {
				_, name, _ := provider.Collider()
				if _, err := w.layerFilter2D(name); err != nil {
					return empty, err
				}
			}
			proj, err := backend.ProjectBody(k.id)
			if err != nil {
				return empty, err
			}
			if proj != nil {
				if d.registered == nil {
					d.registered = make(map[int64]bool)
				}
				d.registered[k.id] = true
			}
		}
	}
	image, park, err := backend.ExportMigration(members, d.observe)
	d.planar = image
	return park, err
}

func (d *transferPayload) stagePlanar(b collision.WorkerBackend) (transferStage, error) {
	tx := d.tx
	src, dst := tx.src, tx.dst
	if b == nil && d.planar == nil && !d.layers && dst.space0.layers == nil {
		return transferStage{}, nil
	}
	move := collision.Transfer{Members: make([]collision.TransferMember, len(tx.members)), Teleport: tx.teleport, MaxPenetration: float64(tx.placement.MaxPenetration)}
	if !tx.teleport {
		move.SameEntity = d.sameEntity
	}
	if tx.teleport {
		q := tx.transform.Rotation
		if q.X != 0 || q.Y != 0 {
			// A 3D-only group may rotate freely on a Worker which also
			// hosts a planar simulation for unrelated entities.
			for _, m := range tx.members {
				if _, schema := m.entity.(ColliderProvider); schema && dst.space0.layers != nil {
					return transferStage{}, fmt.Errorf("golem: nonplanar rotation of 2D body %d: %w", m.id, p.ErrUnsupported)
				}
				if d.planar != nil {
					return transferStage{}, p.ErrUnsupported
				}
				if b != nil {
					if projection, err := b.ProjectBody(m.id); err != nil || projection != nil {
						return transferStage{}, fmt.Errorf("golem: nonplanar rotation of 2D body %d: %w", m.id, p.ErrUnsupported)
					}
				}
			}
			return transferStage{}, nil
		}
		move.Angle = math.Remainder(2*math.Atan2(float64(q.Z), float64(q.W)), 2*math.Pi)
		move.Translation = collision.Vec2{X: float64(tx.transform.Position.X), Y: float64(tx.transform.Position.Y)}
	}
	additions, err := d.planarMembers(b, move.Members)
	if err != nil {
		return transferStage{}, err
	}
	var stage transferStage
	if b != nil || d.planar != nil {
		var existing collision.TransferStage
		if b != nil {
			existing, err = b.PrepareLocal(move)
		} else {
			existing, err = d.planar.Stage(dst.backend2D(), move)
		}
		if err != nil {
			return transferStage{}, fmt.Errorf("golem: 2D transfer from Worker %d (%T) to Worker %d (%T): %w", src.id, b, dst.id, dst.backend2D(), err)
		}
		stage = transferStage{validate: existing.Validate, rollback: existing.Rollback, commit: existing.Commit, after: existing.After}
	}
	if additions == nil {
		return stage, nil
	}
	// Use the full member list for both stages so each excludes all of the
	// group's destination replicas. Only the live source has handles to remap.
	stages := transferStages{stage}
	factory, ok := additions.(collision.MigrationBackend)
	if !ok {
		return transferStage{}, errors.Join(p.ErrUnsupported, d.rollback(stages))
	}
	synthetic, _, err := factory.ExportMigration(move.Members, nil)
	if err != nil {
		return transferStage{}, errors.Join(err, d.rollback(stages))
	}
	if synthetic == nil {
		return transferStage{}, errors.Join(p.ErrInvalid, d.rollback(stages))
	}
	added, err := synthetic.Stage(dst.backend2D(), move)
	if err != nil {
		return transferStage{}, errors.Join(fmt.Errorf("golem: Worker %d staging new 2D colliders: %w", dst.id, err), d.rollback(stages))
	}
	stages = append(stages, transferStage{validate: added.Validate, rollback: added.Rollback, commit: added.Commit})
	return transferStage{validate: stages.validate, rollback: stages.rollback, commit: stages.commit, after: stages.after}, nil
}

// A region without layers may have direct registrations or no backend at
// all. Only synthesize a schema collider when no source registration exists.
func (d *transferPayload) planarMembers(b collision.WorkerBackend, members []collision.TransferMember) (collision.WorkerBackend, error) {
	tx := d.tx
	src, dst := tx.src, tx.dst
	var additions collision.WorkerBackend
	for i, m := range tx.members {
		member := &members[i]
		member.ID = m.id
		member.Position = collision.Vec2{X: float64(m.to.Position.X), Y: float64(m.to.Position.Y)}
		if r := dst.replicas[m.id]; r != nil && r.local.projectionBackend != nil {
			member.ReplaceReplica = sameService(dst.backend2D(), r.local.projectionBackend)
		}
		provider, schema := m.entity.(ColliderProvider)
		if !schema || !d.layers && dst.space0.layers == nil {
			continue
		}
		shape, name, trigger := provider.Collider()
		exists := src == dst || d.registered[m.id]
		if exists && !d.layers && src != dst {
			continue
		}
		filter, err := dst.layerFilter2D(name)
		if err != nil {
			return nil, err
		}
		member.Filter = filter
		if exists {
			continue
		}
		if additions == nil {
			factory, ok := dst.backend2D().(collision.TransferSourceFactory)
			if !ok {
				return nil, fmt.Errorf("golem: Worker %d backend %T lacks NewTransferSource for schema collider %d: %w", dst.id, dst.backend2D(), m.id, p.ErrUnsupported)
			}
			additions = factory.NewTransferSource()
			if nilService(additions) || sameService(additions, b) || sameService(additions, dst.backend2D()) {
				return nil, fmt.Errorf("golem: Worker %d needs a private 2D transfer source: %w", dst.id, p.ErrUnsupported)
			}
		}
		if !validSchemaShape2D(shape) {
			return nil, fmt.Errorf("golem: invalid 2D schema collider for entity %d: %w", m.id, p.ErrInvalid)
		}
		additions.Add(m.id, shape, filter.Layer, filter.Mask, trigger)
		additions.Update(m.id, member.Position.X, member.Position.Y)
	}
	return additions, nil
}

func validSchemaShape2D(shape collision.Shape) bool {
	switch s := shape.(type) {
	case collision.Circle:
		return s.R > 0 && !math.IsInf(s.R, 0)
	case collision.AABB:
		return s.W > 0 && s.H > 0 && !math.IsInf(s.W, 0) && !math.IsInf(s.H, 0)
	}
	return false
}

// A region may intentionally have no physical replicas. Bound diagnostics
// across all its neighbours without retaining any Worker or entity IDs.
var captureLog2D, correctionLog2D atomic.Int64

func allowProjectionLog(next *atomic.Int64) bool {
	now := time.Now().UnixNano()
	prev := next.Load()
	return now >= prev && next.CompareAndSwap(prev, now+int64(time.Second))
}

func (w *Worker) captureProjection2D(id int64, c *physicalCopy, b collision.WorkerBackend) {
	if c.legacy.add2D {
		c.projectionLayer = c.legacy.layer2D
		c.legacy.add2D = false
	}
	project, err := b.ProjectBody(id)
	if err != nil {
		if allowProjectionLog(&captureLog2D) {
			log.Printf("golem: Worker %d entity %d skipping 2D projection from %T: %v", w.id, id, b, err)
		}
		return
	}
	c.projection = project
}

func (local *localBody) removeProjection2D(id int64) {
	if b := local.projectionBackend; b != nil {
		// Game code may have replaced the proxy with a direct registration
		// since the previous sample. Never remove that replacement by ID.
		if projections, ok := b.(interface{ RemoveProjection(int64) }); ok {
			projections.RemoveProjection(id)
		} else {
			b.Remove(id)
		}
		local.projectionBackend = nil
	}
}

func (w *Worker) correctProjection2D(id int64, local *localBody, c *physicalCopy) {
	b := w.backend2D()
	if local.projectionBackend != nil && !sameService(local.projectionBackend, b) {
		local.removeProjection2D(id)
	}
	var err error
	var filter *collision.LayerFilter
	if c.projectionLayer != "" {
		filter, err = w.layerFilter2D(c.projectionLayer)
	}
	if err == nil {
		if _, ok := b.(collision.WorkerBackend); !ok {
			err = p.ErrUnsupported
		} else {
			err = c.projection(b, filter)
		}
	}
	if err != nil {
		local.removeProjection2D(id)
		if allowProjectionLog(&correctionLog2D) {
			log.Printf("golem: Worker %d entity %d skipping 2D projection on %T: %v", w.id, id, b, err)
		}
		return
	}
	local.projectionBackend = b
}

func (w *Worker) guardPlanarTeleports(backend any) {
	if w == nil {
		return
	}
	guard, ok := backend.(interface{ SetTeleportGuard(func(int64) bool) })
	if !ok {
		return
	}
	guard.SetTeleportGuard(func(id int64) bool {
		if w.transferring || w.outgoing[id] != nil {
			return false
		}
		if !w.Partitioned() && w.groups[id] == nil {
			if _, published := w.reg.PublishedSpace(id); !published {
				return true
			}
		}
		c, err := w.resolveGroup(id, nil)
		return err == nil && !c.grouped()
	})
}
