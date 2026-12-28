package collisioncp

import (
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/jakecoffman/cp/v2"
)

var _ collision.WorkerBackend = (*CpBackend)(nil)

// NewTransferSource returns a private space for staging new schema colliders.
func (*CpBackend) NewTransferSource() collision.WorkerBackend { return New() }

// HandleRemap maps retired native handles to replacements, including helpers.
// Keys are for identity comparisons only. Values belong to the receiving tick.
type HandleRemap struct {
	Bodies map[*cp.Body]*cp.Body
	Shapes map[*cp.Shape]*cp.Shape
	Joints map[*cp.Constraint]*cp.Constraint
}

// OnTransfer sets the receiving backend's post-publication callback. The game
// may rebind native handles here or resolve stable entity and JointID values.
func (b *CpBackend) OnTransfer(fn func(HandleRemap)) { b.onTransfer = fn }

type jointRecord struct {
	id    JointID
	a, b  int
	desc  JointDesc
	angle float64
}

type sourceImage struct {
	bodies      []bodyRecord
	joints      []jointRecord
	handles     []*cp.Body
	shapes      [][]*cp.Shape
	constraints []*cp.Constraint
}

func (b *CpBackend) captureAssembly(members []collision.TransferMember) (sourceImage, error) {
	var im sourceImage
	var roots []*cp.Body
	for _, m := range members {
		e, ok := b.entries[m.ID]
		if !ok {
			continue
		}
		if e.proxy != nil {
			return im, errors.New("collisioncp: cannot move a replica")
		}
		if e.circle != nil {
			im.bodies = append(im.bodies, deferredRecord(m.ID, e))
			im.handles = append(im.handles, nil)
			im.shapes = append(im.shapes, nil)
			continue
		}
		if id, ok := e.body.UserData.(int64); !ok || id != m.ID {
			return im, errors.New("collisioncp: invalid entity binding")
		}
		roots = append(roots, e.body)
	}
	g, err := b.assembly(roots)
	if err != nil {
		return im, err
	}
	if g.anchored {
		return im, errors.New("collisioncp: cannot transfer a world attachment")
	}
	indices := make(map[*cp.Body]int)
	islands := make(map[*cp.Body]int)
	for _, body := range g.bodies {
		i := len(im.bodies)
		indices[body] = i
		r, shapes, err := b.record(body, false)
		if err != nil {
			return im, err
		}
		if r.sleeping {
			root := body.ComponentRoot()
			if _, ok := islands[root]; !ok {
				islands[root] = i
			}
			r.island = islands[root]
		}
		im.bodies = append(im.bodies, r)
		im.handles = append(im.handles, body)
		im.shapes = append(im.shapes, shapes)
	}
	// Insertion order keeps the solver order stable across round trips.
	slices.SortFunc(g.joints, func(a, b *managedJoint) int {
		return cmp.Compare(a.id, b.id)
	})
	for _, j := range g.joints {
		desc, angle, err := j.snapshot()
		if err != nil {
			return im, err
		}
		im.joints = append(im.joints, jointRecord{j.id, indices[j.native.A()], indices[j.native.B()], desc, angle})
		im.constraints = append(im.constraints, j.native)
	}
	return im, nil
}

func (im *sourceImage) unchanged(other sourceImage) bool {
	if !slices.Equal(im.handles, other.handles) || !slices.Equal(im.constraints, other.constraints) ||
		!slices.Equal(im.joints, other.joints) || !reflect.DeepEqual(im.bodies, other.bodies) {
		return false
	}
	for i := range im.shapes {
		if !slices.Equal(im.shapes[i], other.shapes[i]) {
			return false
		}
	}
	return true
}

// PrepareTransfer captures complete mobile components, builds detached native
// replacements, then checks the final volumes. No live body is inserted or
// removed until Commit. Dropping the private stage performs a full rollback.
func (b *CpBackend) PrepareTransfer(dst collision.Backend, move collision.Transfer) (collision.TransferStage, error) {
	var stage collision.TransferStage
	if err := move.Validate(); err != nil {
		return stage, err
	}
	im, err := b.captureAssembly(move.Members)
	if err != nil || len(im.bodies) == 0 {
		return stage, err
	}
	d, ok := dst.(*CpBackend)
	if !ok || d == nil {
		return stage, errors.New("collisioncp: missing compatible destination")
	}
	members := make(map[int64]collision.TransferMember)
	ids := make([]collision.TransferMember, len(move.Members))
	for i, m := range move.Members {
		if m.Filter != nil {
			f := *m.Filter
			m.Filter = &f
		}
		members[m.ID] = m
		ids[i].ID = m.ID
	}
	remap := HandleRemap{make(map[*cp.Body]*cp.Body), make(map[*cp.Shape]*cp.Shape), make(map[*cp.Constraint]*cp.Constraint)}
	next := make([]stagedBody, len(im.bodies))
	for i, r := range im.bodies {
		var m collision.TransferMember
		if r.primary >= 0 {
			m, ok = members[r.id]
			if !ok {
				return stage, fmt.Errorf("collisioncp: incomplete assembly, missing entity %d", r.id)
			}
		}
		r.shapes = slices.Clone(r.shapes)
		if err := r.transform(move, m); err != nil {
			return stage, err
		}
		next[i] = r.stage()
		if old := im.handles[i]; old != nil {
			remap.Bodies[old] = next[i].body
		}
		for k, old := range im.shapes[i] {
			remap.Shapes[old] = next[i].shapes[k]
		}
	}
	joints := slices.Clone(im.joints)
	for i := range joints {
		j := &joints[i]
		if b != d && d.joints[j.id] != nil {
			return stage, errors.New("collisioncp: occupied destination joint ID")
		}
		// The gear equation is ratio*angleB - angleA = phase.
		if j.desc.Kind == Gear {
			j.desc.Phase += (j.desc.Ratio - 1) * move.Angle
			if !finite(j.desc.Phase) {
				return stage, errors.New("collisioncp: invalid transformed gear phase")
			}
		}
		c := j.desc.build(next[j.a].body, next[j.b].body)
		if ratchet, ok := c.Class.(*cp.RatchetJoint); ok {
			ratchet.Angle = j.angle
		}
		remap.Joints[im.constraints[i]] = c
	}
	tolerance := move.MaxPenetration
	var prior *priorPlacement
	if !move.Teleport && b != d {
		prior = &priorPlacement{b, im.bodies, move.SameEntity}
	}
	retiring := make(map[*cp.Body]bool, len(im.handles))
	for _, body := range im.handles {
		if body != nil {
			retiring[body] = true
		}
	}
	validate := func() error {
		if err := transferReady(b.space); err != nil {
			return err
		}
		if err := transferReady(d.space); err != nil {
			return err
		}
		exclude := make(map[*cp.Body]bool)
		if b == d {
			exclude = retiring
		} else if err := checkTransferHandlers(b.space, next, retiring); err != nil {
			return err
		}
		for id, m := range members {
			if e, exists := d.entries[id]; exists && d != b {
				if !m.ReplaceReplica || e.proxy == nil {
					return fmt.Errorf("collisioncp: occupied destination ID %d", id)
				}
				exclude[e.body] = true
			}
		}
		if err := checkTransferHandlers(d.space, next, exclude); err != nil {
			return err
		}
		return d.validatePlacement(next, exclude, members, tolerance, prior)
	}
	if err := validate(); err != nil {
		return stage, err
	}
	stage.Validate = func() error {
		now, err := b.captureAssembly(ids)
		if err != nil {
			return err
		}
		if !im.unchanged(now) {
			return errors.New("collisioncp: assembly changed during transfer")
		}
		return validate()
	}
	stage.Commit = func() {
		for _, j := range joints {
			b.RemoveJoint(j.id)
		}
		for i, r := range im.bodies {
			if r.primary >= 0 {
				b.Remove(r.id)
			} else {
				b.removeBody(im.handles[i])
			}
		}
		d.materializeSpace()
		for _, item := range next {
			d.installBody(item, false)
		}
		for i, j := range joints {
			d.installJoint(j.id, remap.Joints[im.constraints[i]], j.desc)
		}
		// A teleport invalidates the old support contacts, idle timers and
		// solver bias. Keep the newly installed bodies awake.
		if !move.Teleport {
			restoreSleep(d.space, next)
		}
	}
	if fn := d.onTransfer; fn != nil {
		stage.After = func() { fn(remap) }
	}
	return stage, nil
}

func (b *CpBackend) validatePlacement(next []stagedBody, exclude map[*cp.Body]bool, members map[int64]collision.TransferMember, tolerance float64, prior *priorPlacement) error {
	// Keep query-only circle scenes deferred on rejection. Materialized
	// spaces use the native broad phase, including unregistered terrain.
	if b.circles.disabled {
		b.flushDirty()
	}
	for i, item := range next {
		for k, probe := range item.shapes {
			if probe.Sensor() {
				continue
			}
			blocked := false
			check := func(other *cp.Shape, points *cp.ContactPointSet) {
				if blocked || other.Sensor() || exclude[other.Body()] {
					return
				}
				depth := penetration(probe, other, points)
				if !finite(depth) || depth > tolerance && (prior == nil || !prior.permits(b, i, k, probe, other, depth)) {
					blocked = true
				}
			}
			if b.circles.disabled {
				b.space.ShapeQuery(probe, check)
			} else {
				for id, e := range b.entries {
					if _, ok := members[id]; ok || e.trigger || e.circle.filter.Reject(probe.Filter) {
						continue
					}
					other := deferredRecord(id, e).stage().shapes[0]
					points := cp.ShapesCollide(probe, other)
					check(other, &points)
				}
			}
			if blocked {
				return fmt.Errorf("collisioncp: obstructed 2D landing for entity %d or its helper", item.record.id)
			}
		}
	}
	return nil
}
