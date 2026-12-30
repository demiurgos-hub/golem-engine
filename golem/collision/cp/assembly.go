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
	prior       []priorOverlap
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

// PrepareLocal stages an in-place teleport without exporting a live backend.
func (b *CpBackend) PrepareLocal(move collision.Transfer) (collision.TransferStage, error) {
	image, _, err := b.ExportMigration(move.Members, nil)
	if err != nil || image == nil {
		return collision.TransferStage{}, err
	}
	im := image.(*sourceImage)
	stage, err := im.stage(b, move, true)
	if err != nil {
		return collision.TransferStage{}, err
	}
	validate, commit := stage.Validate, stage.Commit
	ids := slices.Clone(move.Members)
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
	stage.Commit = func() { b.removeAssembly(im); commit() }
	return stage, nil
}

func (b *CpBackend) removeAssembly(im *sourceImage) {
	for _, j := range im.joints {
		b.RemoveJoint(j.id)
	}
	for i, r := range im.bodies {
		if r.primary >= 0 {
			b.Remove(r.id)
		} else {
			b.removeBody(im.handles[i])
		}
	}
}

// ExportMigration captures detached body and joint descriptions. Native
// pointers in the image are opaque remapping keys on the receiving side.
func (b *CpBackend) ExportMigration(members []collision.TransferMember, observe func(int64)) (collision.MigrationImage, collision.Parking, error) {
	var park collision.Parking
	if err := transferReady(b.space); err != nil {
		return nil, park, err
	}
	im, err := b.captureAssembly(members)
	if err != nil || len(im.bodies) == 0 {
		return nil, park, err
	}
	old := make([]stagedBody, len(im.bodies))
	retiring := make(map[*cp.Body]bool)
	for i, r := range im.bodies {
		if im.handles[i] != nil {
			old[i] = stagedBody{im.handles[i], im.shapes[i], r}
			retiring[im.handles[i]] = true
		} else {
			old[i] = r.stage()
		}
	}
	if err := checkTransferHandlers(b.space, old, retiring); err != nil {
		return nil, park, err
	}
	im.prior = b.captureOverlaps(old, retiring, observe)
	var guards []stagedBody
	park.Suspend = func() error {
		if err := transferReady(b.space); err != nil {
			return err
		}
		// Leave non-integrating copies in the broad phase so other bodies
		// cannot occupy the return footprint. Never step the parked handles.
		b.removeAssembly(&im)
		b.materializeSpace()
		for _, r := range im.bodies {
			r.dynamic = false
			r.velocity, r.force, r.spin, r.torque = cp.Vector{}, cp.Vector{}, 0, 0
			guard := r.stage()
			b.installBody(guard, true)
			if r.primary >= 0 {
				e := b.entries[r.id]
				e.guard = true
				b.entries[r.id] = e
			}
			guards = append(guards, guard)
		}
		return nil
	}
	park.Retire = func() {
		for _, g := range guards {
			if g.record.primary < 0 {
				b.removeBody(g.body)
			} else if b.entries[g.record.id].body == g.body {
				b.Remove(g.record.id)
			}
		}
	}
	park.Resume = func() {
		park.Retire()
		for _, item := range old {
			b.installBody(item, false)
		}
		for i, j := range im.joints {
			b.installJoint(j.id, im.constraints[i], j.desc)
		}
		restoreSleep(b.space, old)
	}
	return &im, park, nil
}

// Stage validates and prepares the native assembly on the destination tick.
func (im *sourceImage) Stage(dst collision.Backend, move collision.Transfer) (collision.TransferStage, error) {
	return im.stage(dst, move, false)
}
func (im *sourceImage) stage(dst collision.Backend, move collision.Transfer, local bool) (collision.TransferStage, error) {
	var stage collision.TransferStage
	if err := move.Validate(); err != nil {
		return stage, err
	}
	d, ok := dst.(*CpBackend)
	if !ok || d == nil {
		return stage, errors.New("collisioncp: missing compatible destination")
	}
	members := make(map[int64]collision.TransferMember)

	for _, m := range move.Members {
		if m.Filter != nil {
			f := *m.Filter
			m.Filter = &f
		}
		members[m.ID] = m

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
		if !local && d.joints[j.id] != nil {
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
	if !move.Teleport && !local {
		prior = &priorPlacement{im.prior, move.SameEntity}
	}
	retiring := make(map[*cp.Body]bool, len(im.handles))
	for _, body := range im.handles {
		if body != nil {
			retiring[body] = true
		}
	}
	validate := func() error {
		if err := transferReady(d.space); err != nil {
			return err
		}
		exclude := make(map[*cp.Body]bool)
		if local {
			exclude = retiring
		}
		for id, m := range members {
			if e, exists := d.entries[id]; exists && !local {
				if !m.ReplaceReplica || e.proxy == nil || e.guard {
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
	stage.Validate = validate
	stage.Commit = func() {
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
