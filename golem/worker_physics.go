package golem

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// Optional backend capabilities use existing portable descriptions, so the
// runtime also builds against released backends without migration support.
type mobile2D interface {
	CaptureBody(int64) (func(collision.Backend), bool)
	TeleportBody(int64, float64, float64)
}
type transferWorld interface {
	CaptureBody(p.BodyHandle) (p.CheckpointBody, []p.CheckpointCollider, []p.ShapeDesc, error)
	ImportBody(p.CheckpointBody, []p.CheckpointCollider, []p.ShapeDesc) (p.BodyHandle, error)
	CorrectBody(p.BodyHandle, p.CheckpointBody) error
}
type bodyImage struct {
	Body      p.CheckpointBody
	Colliders []p.CheckpointCollider
	Shapes    []p.ShapeDesc
}
type physicalCopy struct {
	legacy                       colliderAdd
	shape                        CollisionShape
	shape3D                      CollisionShape3D
	layer, mask, layer3D, mask3D uint32
	trigger, trigger3D           bool
	planar                       func(collision.Backend)
	body                         *bodyImage
}
type localBody struct {
	handle p.BodyHandle
	source *physicalCopy
}

func (w *Worker) capturePhysical(e Entity) (*physicalCopy, error) {
	if w.physics == nil && w.space0.collision == nil && w.space0.collision3D == nil &&
		w.space0.layers == nil && w.space0.layers3D == nil {
		return nil, nil
	}
	id := e.EntityID()
	legacy, err := w.planColliderAdd(&w.space0, e)
	if err != nil {
		return nil, err
	}
	var c physicalCopy
	c.legacy = legacy
	if b, ok := w.space0.collision.(interface {
		ShapeFor(int64) (CollisionShape, uint32, uint32, bool, bool)
	}); ok && !legacy.add2D {
		c.shape, c.layer, c.mask, c.trigger, _ = b.ShapeFor(id)
	}
	if b, ok := w.space0.collision3D.(interface {
		ShapeFor(int64) (CollisionShape3D, uint32, uint32, bool, bool)
	}); ok && !legacy.add3D {
		c.shape3D, c.layer3D, c.mask3D, c.trigger3D, _ = b.ShapeFor(id)
	}
	if b, ok := w.space0.collision.(mobile2D); ok {
		if im, found := b.CaptureBody(id); found {
			c.planar = im
		}
	}
	if ps := w.physics; ps != nil && ps.agents[id] != nil {
		tw, ok := ps.world.(transferWorld)
		if !ok {
			return nil, fmt.Errorf("%w: physics backend cannot transfer bodies", p.ErrUnsupported)
		}
		if err := ps.world.Synchronize(); err != nil {
			return nil, err
		}
		im, colliders, shapes, err := tw.CaptureBody(ps.agents[id].body)
		if err != nil {
			return nil, err
		}
		c.body = &bodyImage{im, colliders, shapes}
	}
	if c.planar == nil && c.body == nil && c.shape == nil && c.shape3D == nil && !legacy.add2D && !legacy.add3D {
		return nil, nil
	}
	return &c, nil
}

func (w *Worker) checkBody(c *physicalCopy) error {
	if c == nil {
		return nil
	}
	if c.body != nil {
		if ready, _, _ := w.PhysicsReady(); !ready {
			return p.ErrBusy
		}
		if _, ok := w.physics.world.(transferWorld); !ok {
			return p.ErrUnsupported
		}
	}
	if c.planar != nil {
		if _, ok := w.space0.collision.(mobile2D); !ok {
			return p.ErrUnsupported
		}
	}
	if c.shape != nil && w.space0.collision == nil || c.shape3D != nil && w.space0.collision3D == nil {
		return p.ErrUnsupported
	}
	if c.legacy.add2D {
		l := w.space0.layers
		if l == nil || !l.Bound() {
			return p.ErrUnsupported
		}
		if _, _, ok := l.Lookup(c.legacy.layer2D); !ok {
			return p.ErrUnsupported
		}
	}
	if c.legacy.add3D {
		l := w.space0.layers3D
		if l == nil || !l.Bound() {
			return p.ErrUnsupported
		}
		if _, _, ok := l.Lookup(c.legacy.layer3D); !ok {
			return p.ErrUnsupported
		}
	}
	return nil
}

func (w *Worker) removeCopy(id int64, r *replica) error {
	c := r.local.source
	if c == nil {
		return nil
	}
	if c.legacy.add2D {
		w.space0.layers.Remove(id)
	} else if c.planar != nil || c.shape != nil {
		w.space0.collision.Remove(id)
	}
	if c.legacy.add3D {
		w.space0.layers3D.Remove(id)
	} else if c.shape3D != nil {
		w.space0.collision3D.Remove(id)
	}
	r.local.source = nil
	if c.body != nil {
		if err := w.physics.world.DestroyBody(r.local.handle, p.Teleported); err != nil {
			return err
		}
		return w.physics.world.Synchronize()
	}
	return nil
}

func (w *Worker) addShapes(id int64, c *physicalCopy) {
	w.space0.applyColliderAdd(id, c.legacy)
	if c.shape != nil {
		w.space0.collision.Add(id, c.shape, c.layer, c.mask, c.trigger)
	}
	if c.shape3D != nil {
		w.space0.collision3D.Add(id, c.shape3D, c.layer3D, c.mask3D, c.trigger3D)
	}
}

func sameCopyShape(a, b *physicalCopy) bool {
	if !reflect.DeepEqual(a.legacy, b.legacy) ||
		a.shape != b.shape || a.layer != b.layer || a.mask != b.mask || a.trigger != b.trigger ||
		a.shape3D != b.shape3D || a.layer3D != b.layer3D || a.mask3D != b.mask3D || a.trigger3D != b.trigger3D ||
		(a.planar == nil) != (b.planar == nil) || (a.body == nil) != (b.body == nil) {
		return false
	}
	if a.body == nil {
		return true
	}
	da, db := a.body.Body.Description, b.body.Body.Description
	return da.Mode == db.Mode && da.Controller.Enabled == db.Controller.Enabled && reflect.DeepEqual(a.body.Colliders, b.body.Colliders) && reflect.DeepEqual(a.body.Shapes, b.body.Shapes)
}

func (w *Worker) correctBody(r *replica) error {
	id := r.EntityID()
	c, old := r.sample.physical, r.local.source
	if c == nil {
		return w.removeCopy(id, r)
	}
	if err := w.checkBody(c); err != nil {
		// A destination can stream geometry in after the view arrives.
		// Never publish speculative physics or kill other Workers for a missing backend.
		return w.removeCopy(id, r)
	}
	if old != nil && !sameCopyShape(old, c) {
		if err := w.removeCopy(id, r); err != nil {
			return err
		}
		old = nil
	}
	if old == nil {
		w.addShapes(id, c)
	}
	if c.planar != nil {
		c.planar(w.space0.collision)
	}
	if (c.legacy.add2D || c.shape != nil) && c.planar == nil {
		w.space0.collision.Update(id, r.sample.Position.X, r.sample.Position.Y)
	}
	if c.legacy.add3D || c.shape3D != nil {
		w.space0.collision3D.Update(id, r.sample.Position.X, r.sample.Elevation, r.sample.Position.Y)
	}
	if c.body != nil {
		tw := w.physics.world.(transferWorld)
		var err error
		if old == nil {
			r.local.handle, err = tw.ImportBody(c.body.Body, c.body.Colliders, c.body.Shapes)
		} else {
			err = tw.CorrectBody(r.local.handle, c.body.Body)
		}
		if err != nil {
			return err
		}
	}
	r.local.source = c
	return nil
}

// prepareBody stages an unattached destination body. No entity setters or
// source-world mutations run before final placement has passed.
func (w *Worker) prepareBody(c *physicalCopy, source *physicsAttachment, t *TeleportTarget) (*physicsAttachment, error) {
	im := *c.body
	d := &im.Body.Description
	policy := transferPlacement(PhysicsPlacementPolicy{}, source.config.Placement)
	if t != nil {
		anchor := d.Pose.Compose(source.localAnchor)
		anchor.Position = t.Position
		if t.Rotation != (p.Quat{}) {
			anchor.Rotation = t.Rotation
		}
		d.Pose = anchor.Compose(source.localAnchor.Inverse())
		policy = t.Placement
	}
	ps := w.physics
	h, err := ps.world.(transferWorld).ImportBody(im.Body, im.Colliders, im.Shapes)
	if err != nil {
		return nil, err
	}
	if err = ps.world.Synchronize(); err == nil {
		err = ps.validatePlacement(h, d.Pose, policy)
	}
	if err != nil {
		cleanup := ps.world.DestroyBody(h, p.Deleted)
		return nil, errors.Join(err, cleanup, ps.world.Synchronize())
	}
	a := *source
	a.body = h
	a.policyGeneration++
	return &a, nil
}

func (w *Worker) checkLanding(src *Worker, id int64, t TeleportTarget) error {
	pos := t.Position
	epsilon := float64(t.Placement.MaxPenetration)
	if b, ok := src.space0.collision.(interface {
		LandingTest(int64) func(collision.Backend, float64, float64, float64) bool
	}); ok {
		if test := b.LandingTest(id); test != nil && !test(w.space0.collision, float64(pos.X), float64(pos.Y), epsilon) {
			return errors.New("golem: obstructed 2D teleport")
		}
	}
	if b, ok := src.space0.collision3D.(interface {
		LandingTest(int64) func(collision3d.Backend, collision3d.Vec3, float64) bool
	}); ok {
		if test := b.LandingTest(id); test != nil && !test(w.space0.collision3D, collision3d.Vec3{X: float64(pos.X), Y: float64(pos.Y), Z: float64(pos.Z)}, epsilon) {
			return errors.New("golem: obstructed 3D teleport")
		}
	}
	return nil
}

// A loaded profile can still have holes at the requested destination. Do
// this before removing either physical copy, using only destination handles.
func (w *Worker) checkNavigationLanding(cfg NavigationAgentConfig, pos p.Vec3) error {
	n := w.navigation
	ctx := w.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	view, err := n.backend.Acquire(ctx, cfg.Profile)
	if err != nil {
		return err
	}
	if view == nil {
		return p.ErrBusy
	}
	defer view.Release()
	query, err := view.NewQuery(n.config.Limits)
	if err != nil {
		return err
	}
	point := surface.Vec3{X: float64(pos.X), Y: float64(pos.Y), Z: float64(pos.Z)}
	tol := cfg.SupportTolerance
	projected := query.Project(ctx, point, surface.ProjectionOptions{Horizontal: tol, Up: tol, Down: tol}, cfg.Filter)
	if projected.Code != surface.Complete || projected.Location == nil || navDistance(point, projected.Location.Position()) > tol {
		return errors.New("golem: teleport destination lacks navigation support")
	}
	if n.backend.CurrentRevision(cfg.Profile) != view.Revision() {
		return p.ErrBusy
	}
	return nil
}

func (w *Worker) moveServices(src *Worker, e Entity, t *TeleportTarget) (err error) {
	id := e.EntityID()
	if t != nil {
		if err = w.checkLanding(src, id, *t); err != nil {
			return err
		}
	}
	c, err := src.capturePhysical(e)
	if err != nil {
		return err
	}
	if err = w.checkBody(c); err != nil {
		return err
	}
	var agent *navigationAgent
	if n := src.navigation; n != nil {
		agent = n.agents[id]
	}
	if agent != nil {
		n := w.navigation
		if n == nil || !w.NavigationReady().Ready || n.backend.CurrentRevision(agent.config.Profile) == 0 {
			return p.ErrBusy
		}
		if t != nil {
			if err := w.checkNavigationLanding(agent.config, t.Position); err != nil {
				return err
			}
		}
	}
	if src.paths[id] != nil && len(src.paths[id].path) > 0 && w.space0.navBackend == nil {
		return p.ErrUnsupported
	}
	if c != nil && c.body != nil {
		ps := src.physics
		if ps.geometryOwns(ps.agents[id].body) {
			return p.ErrUnsupported
		}
		if _, pending := ps.pendingDeletes[id]; pending {
			return p.ErrBusy
		}
		if t == nil && ps.trajectories[id].active() {
			return p.ErrBusy
		}
	}
	// Exclude the old predicted copy from placement queries. On rejection
	// rebuild it from its last immutable owner sample.
	old := w.replicas[id]
	if old != nil {
		if err = w.removeCopy(id, old); err != nil {
			return err
		}
		defer func() {
			if err != nil && w.replicas[id] == old {
				if restore := w.correctBody(old); restore != nil {
					w.fault = restore
				}
			}
		}()
	}
	var next *physicsAttachment
	if c != nil && c.body != nil {
		ps := src.physics
		prior := ps.agents[id]
		if next, err = w.prepareBody(c, prior, t); err != nil {
			return err
		}
	}
	var navState NavigationState
	if agent != nil {
		navState = agent.state
	}
	if src.depart != nil {
		src.depart(e, w.id)
	}
	if next != nil {
		ps := src.physics
		handle := ps.agents[id].body
		if err = ps.detach(id, p.Teleported); err != nil {
			src.fault = err
			return errors.Join(err, w.physics.world.DestroyBody(next.body, p.Deleted))
		}
		ps.retire(handle)
		if err = synchronizeRetired("Worker transfer", []*physicsService{ps}); err != nil {
			src.fault = err
			return err
		}
		w.physics.agents[id] = next
		w.physics.bodies[next.body] = id
	}
	src.navigation.detach(id)
	if old != nil {
		if err = w.dropReplica(id, false); err != nil {
			return err
		}
	}
	if c != nil {
		src.unregisterCollider(e)
		if c.shape != nil {
			src.space0.collision.Remove(id)
		}
		if c.shape3D != nil {
			src.space0.collision3D.Remove(id)
		}
		w.addShapes(id, c)
		if c.planar != nil {
			if !c.legacy.add2D {
				src.space0.collision.Remove(id)
			}
			c.planar(w.space0.collision)
			if t != nil {
				q := targetPoint(e, *t)
				w.space0.collision.(mobile2D).TeleportBody(id, q.X, q.Y)
			}
		}
	}
	if agent != nil {
		w.navigation.addAgent(id, agent.config)
		a := w.navigation.agents[id]
		if t == nil && navState.HasDestination {
			a.state.HasDestination = true
			a.state.Destination = navState.Destination
			a.state.Mode = NavigationPending
			a.needsPath = true
		}
	}
	if path := src.paths[id]; path != nil {
		delete(src.paths, id)
		path.srv = w.Server
		path.pathMoveGen = 0
		if t != nil {
			path.ResetPath()
		} else if len(path.path) > 0 {
			path.SetDestination(w.Server, path.goal.X, path.goal.Y)
		}
	}
	return nil
}

func (w *Worker) finishServices(e Entity) {
	id := e.EntityID()
	if ps := w.physics; ps != nil && ps.agents[id] != nil {
		a := ps.agents[id]
		a.incarnation, _ = w.reg.Incarnation(id)
		state, err := ps.world.Body(a.body)
		if err != nil {
			w.fault = err
			return
		}
		ps.write(a, state, true)
	} else {
		if b := w.space0.collision; b != nil {
			x, y := e.Position()
			b.Update(id, float64(x), float64(y))
		}
		if b := w.space0.collision3D; b != nil {
			if sp, ok := e.(registry.Spatial3DEntity); ok {
				x, y, z := sp.Position3D()
				b.Update(id, float64(x), float64(y), float64(z))
			}
		}
	}
}

func (w *Worker) replicaPair(a, b int64) bool {
	if w.replicas[a] == nil && w.replicas[b] == nil {
		return false
	}
	return w.AuthorityGeneration(a) == 0 && w.AuthorityGeneration(b) == 0
}

func (ps *physicsService) contacts(events []p.ContactEvent) []p.ContactEvent {
	out := slices.Clone(events)
	if ps.server != nil && ps.server.Partitioned() {
		out = slices.DeleteFunc(out, func(e p.ContactEvent) bool {
			return ps.server.worker.replicaPair(e.OwnerA, e.OwnerB)
		})
	}
	return out
}
