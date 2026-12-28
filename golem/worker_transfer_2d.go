package golem

import (
	"fmt"
	"log"
	"math"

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
	if from == nil {
		return transferStage{}, nil
	}
	b, ok := from.(collision.WorkerBackend)
	if !ok {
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
	move := collision.Transfer{Members: make([]collision.TransferMember, len(tx.members)), Teleport: tx.teleport, MaxPenetration: float64(tx.placement.MaxPenetration)}
	if tx.teleport {
		q := tx.transform.Rotation
		if q.X != 0 || q.Y != 0 {
			// A 3D-only group may rotate freely on a Worker which also
			// hosts a planar simulation for unrelated entities.
			for _, m := range tx.members {
				if projection, err := b.ProjectBody(m.id); err != nil || projection != nil {
					return transferStage{}, fmt.Errorf("golem: nonplanar rotation of 2D body %d: %w", m.id, p.ErrUnsupported)
				}
			}
			return transferStage{}, nil
		}
		move.Angle = math.Remainder(2*math.Atan2(float64(q.Z), float64(q.W)), 2*math.Pi)
		move.Translation = collision.Vec2{X: float64(tx.transform.Position.X), Y: float64(tx.transform.Position.Y)}
	}
	for i, m := range tx.members {
		member := &move.Members[i]
		member.ID = m.id
		member.Position = collision.Vec2{X: float64(m.to.Position.X), Y: float64(m.to.Position.Y)}
		if r := dst.replicas[m.id]; r != nil && r.local.projectionBackend != nil {
			member.ReplaceReplica = sameService(dst.backend2D(), r.local.projectionBackend)
		}
		if provider, ok := m.entity.(ColliderProvider); ok && src.space0.layers != nil {
			_, name, _ := provider.Collider()
			if _, err := src.layerFilter2D(name); err != nil {
				return transferStage{}, err
			}
			filter, err := dst.layerFilter2D(name)
			if err != nil {
				return transferStage{}, err
			}
			member.Filter = filter
		}
	}
	stage, err := b.PrepareTransfer(dst.backend2D(), move)
	if err != nil {
		return transferStage{}, fmt.Errorf("golem: 2D transfer from Worker %d (%T) to Worker %d (%T): %w", src.id, b, dst.id, dst.backend2D(), err)
	}
	return transferStage{validate: stage.Validate, rollback: stage.Rollback, commit: stage.Commit, after: stage.After}, nil
}

func (w *Worker) captureProjection2D(id int64, c *physicalCopy, b collision.WorkerBackend) {
	if c.legacy.add2D {
		c.projectionLayer = c.legacy.layer2D
		c.legacy.add2D = false
	}
	project, err := b.ProjectBody(id)
	if err != nil {
		log.Printf("golem: Worker %d entity %d skipping 2D projection from %T: %v", w.id, id, b, err)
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
		log.Printf("golem: Worker %d entity %d skipping 2D projection on %T: %v", w.id, id, b, err)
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
