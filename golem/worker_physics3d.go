package golem

import (
	"errors"
	"fmt"
	"math"
	"slices"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// PhysicsTransferReceiver optionally receives replacement handles on each
// participating entity after the entire group is published, before OnArrival.
// This includes local Worker teleports that rebuild the assembly. Update local
// references here. Do not retain references to the source Worker or world.
type PhysicsTransferReceiver interface {
	OnPhysicsTransfer(PhysicsHandleRemap)
}

// PhysicsHandleRemap maps a complete group's old handles to destination-local
// handles, including joints and helpers. It is immutable and may be retained.
// Application-owned shapes stay live on the source. Their mapped counterparts
// are private imports released with their last destination collider.
type PhysicsHandleRemap struct {
	Source, Destination WorkerID
	from, to            p.AssemblyHandles
}

func remappedHandle[H comparable](h H, from, to []H) (H, bool) {
	if i := slices.Index(from, h); i >= 0 {
		return to[i], true
	}
	var zero H
	return zero, false
}

// Body returns the replacement for an attached body or connected helper.
func (r PhysicsHandleRemap) Body(h p.BodyHandle) (p.BodyHandle, bool) {
	return remappedHandle(h, r.from.Bodies, r.to.Bodies)
}

// Shape returns the destination copy of a transferred shape.
func (r PhysicsHandleRemap) Shape(h p.ShapeHandle) (p.ShapeHandle, bool) {
	return remappedHandle(h, r.from.Shapes, r.to.Shapes)
}

// Collider returns the replacement for a transferred collider.
func (r PhysicsHandleRemap) Collider(h p.ColliderHandle) (p.ColliderHandle, bool) {
	return remappedHandle(h, r.from.Colliders, r.to.Colliders)
}

// Joint returns the replacement for a transferred joint.
func (r PhysicsHandleRemap) Joint(h p.JointHandle) (p.JointHandle, bool) {
	return remappedHandle(h, r.from.Joints, r.to.Joints)
}

func physicsComponent(w *Worker, id int64) (physicalComponent, error) {
	ps := w.physics
	if ps == nil || ps.agents[id] == nil {
		return physicalComponent{}, nil
	}
	world, ok := ps.world.(p.AssemblyWorld)
	if !ok {
		if !w.Partitioned() {
			return physicalComponent{}, nil
		}
		return physicalComponent{}, p.ErrUnsupported
	}
	bodies, anchored, err := world.JointComponent(ps.agents[id].body)
	if err != nil {
		return physicalComponent{}, err
	}
	c := physicalComponent{jointed: len(bodies) > 0, anchored: anchored}
	for _, h := range bodies {
		if entity, attached := ps.bodies[h]; attached {
			c.ids = append(c.ids, entity)
		}
	}
	return c, nil
}

func physicsTransferPose(w *Worker, id int64) (p.Pose, bool, error) {
	if w.physics == nil || w.physics.agents[id] == nil {
		return p.Pose{}, false, nil
	}
	if err := w.physics.world.Synchronize(); err != nil {
		return p.Pose{}, false, err
	}
	state, err := w.physics.body(id)
	return state.Anchor, true, err
}

type assemblyBinding struct {
	prior, next      *physicsAttachment
	previous, action *physicsTrajectory
}

// A controller's support is meaningful only in the world that issued its
// collider handle. A staged platform can support another arriving body.
type assemblySupportWorld interface {
	RefreshAssemblySupport(p.BodyHandle, []p.BodyHandle) (p.CharacterSupport, error)
}

type physicsAssemblyStage struct {
	payload                       *assemblyImage
	tx                            *workerTransfer
	from, to                      p.AssemblyHandles
	bindings                      []assemblyBinding
	destinationRevision           uint64
	initialGeneration, generation uint64
}

func assemblyBackend(w *Worker) (p.AssemblyWorld, error) {
	ps := w.physics
	if ps == nil {
		return nil, fmt.Errorf("%w: Worker %d has no physics world", p.ErrUnsupported, w.id)
	}
	if err := ps.mutable(); err != nil {
		return nil, err
	}
	backend, ok := ps.world.(p.AssemblyWorld)
	if !ok {
		return nil, fmt.Errorf("%w: Worker %d backend %T lacks physics3d.AssemblyWorld", p.ErrUnsupported, w.id, ps.world)
	}
	if err := ps.world.Synchronize(); err != nil {
		return nil, err
	}
	if err := ps.world.Metrics().Fault; err != nil {
		return nil, fmt.Errorf("%w: %v", p.ErrFaulted, err)
	}
	return backend, nil
}

type assemblyParkingWorld interface {
	ParkAssembly(p.AssemblyHandles) error
	ResumeAssembly(p.AssemblyHandles) error
}

type assemblyImage struct {
	image    p.Assembly
	from     p.AssemblyHandles
	members  map[p.BodyHandle]transferMember
	agents   map[int64]*physicsAttachment
	actions  map[int64]*physicsTrajectory
	grounded map[p.BodyHandle]bool
}

func exportAssembly(tx *workerTransfer) (*assemblyImage, error) {
	src := tx.src.physics
	if src == nil {
		return nil, nil
	}
	var roots []p.BodyHandle
	members := make(map[p.BodyHandle]transferMember)
	for _, m := range tx.members {
		if a := src.agents[m.id]; a != nil {
			if _, pending := src.pendingDeletes[m.id]; pending {
				return nil, p.ErrBusy
			}
			if src.bodies[a.body] != m.id || a.policyGeneration == math.MaxUint64 {
				return nil, p.ErrStale
			}
			roots = append(roots, a.body)
			members[a.body] = m
		}
	}
	if len(roots) == 0 {
		return nil, nil
	}
	source, err := assemblyBackend(tx.src)
	if err != nil {
		return nil, err
	}
	image, from, err := source.CaptureAssembly(roots)
	if err != nil {
		return nil, err
	}
	if !matchesAssembly(image, from) || src.retireEpoch == math.MaxUint64 {
		return nil, p.ErrInvalid
	}
	a := &assemblyImage{image: image, from: from, members: members, agents: make(map[int64]*physicsAttachment), actions: make(map[int64]*physicsTrajectory), grounded: make(map[p.BodyHandle]bool)}
	for i, h := range from.Bodies {
		state, err := src.world.Body(h)
		if err != nil {
			return nil, err
		}
		if !validPhysicsState(state) || state.Handle != h || src.geometryOwns(h) {
			return nil, fmt.Errorf("%w: invalid or leased assembly body %v", p.ErrUnsupported, h)
		}
		m, attached := members[h]
		if id, bound := src.bodies[h]; bound != attached || bound && (id != m.id || state.Anchor != m.from || state.Owner != id) {
			return nil, fmt.Errorf("%w: mismatched assembly membership for %v", p.ErrStale, h)
		}
		if !attached && state.Owner != 0 && !tx.exclude[state.Owner] {
			return nil, fmt.Errorf("%w: foreign helper owner %d", p.ErrUnsupported, state.Owner)
		}
		a.grounded[h] = state.Support.Grounded
		if attached {
			prior := *src.agents[m.id]
			a.agents[m.id] = &prior
			if tr := src.trajectories[m.id]; tr != nil {
				action := *tr
				action.request.Segments = slices.Clone(tr.request.Segments)
				a.actions[m.id] = &action
			}
		}
		if tx.teleport {
			transformAssemblyBody(&image.Bodies[i], tx.transform, m.to, attached)
		}
	}
	if tx.teleport {
		for i := range image.Joints {
			d := &image.Joints[i].Description
			// Motor targets are world velocities. Joint frames stay body-local.
			if d.Kind == p.Motor {
				d.LinearVelocity = tx.transform.Rotation.Rotate(d.LinearVelocity)
			}
			if d.Kind == p.Motor || d.Kind == p.Spherical {
				d.AngularVelocity = tx.transform.Rotation.Rotate(d.AngularVelocity)
			}
		}
	}
	if err := image.Validate(); err != nil {
		return nil, err
	}
	return a, nil
}

// Local teleports use the same portable image and retain local handle retirement.
func preparePhysicsAssembly(tx *workerTransfer) (transferStage, error) {
	a, err := exportAssembly(tx)
	if err != nil || a == nil {
		return transferStage{}, err
	}
	return a.stage(tx)
}

func (a *assemblyImage) stage(tx *workerTransfer) (transferStage, error) {
	if a == nil {
		return transferStage{}, nil
	}
	target, err := assemblyBackend(tx.dst)
	if err != nil {
		return transferStage{}, err
	}
	dst := tx.dst.physics
	for id := range a.agents {
		if tx.src != tx.dst && dst.agents[id] != nil {
			return transferStage{}, p.ErrBusy
		}
	}
	image, from, members := a.image, a.from, a.members
	stage := &physicsAssemblyStage{tx: tx, from: from, payload: a, initialGeneration: dst.trajectoryGeneration, generation: dst.trajectoryGeneration}
	stage.to, err = target.ImportAssembly(image)
	if err != nil {
		if errors.Is(err, p.ErrFaulted) || dst.world.Metrics().Fault != nil {
			tx.dst.fault = err
		}
		return transferStage{}, err
	}
	if err := stage.admit(target, image, members); err != nil {
		return transferStage{}, errors.Join(err, stage.rollback())
	}
	stage.destinationRevision = dst.world.Metrics().Revision
	return transferStage{validate: stage.validate, rollback: stage.rollback, commit: stage.commit, after: stage.after}, nil
}

func matchesAssembly(a p.Assembly, h p.AssemblyHandles) bool {
	return len(a.Bodies) == len(h.Bodies) && len(a.Shapes) == len(h.Shapes) &&
		len(a.Colliders) == len(h.Colliders) && len(a.Joints) == len(h.Joints)
}

func transformAssemblyBody(b *p.CheckpointBody, delta, anchor p.Pose, attached bool) {
	d := &b.Description
	// A teleport can remove support. Ordinary handoffs keep the captured
	// sleep state of every member, including jointed helpers.
	if d.Enabled && d.Mode != p.Static {
		d.Awake = true
	}
	if attached {
		d.Pose = anchor.Compose(d.Anchor.Inverse())
	} else {
		d.Pose = delta.Compose(d.Pose)
	}
	r := delta.Rotation
	d.LinearVelocity, d.AngularVelocity = r.Rotate(d.LinearVelocity), r.Rotate(d.AngularVelocity)
	d.Controller.Velocity = r.Rotate(d.Controller.Velocity)
	b.ExternalVelocity, b.ExternalAngularVelocity = r.Rotate(b.ExternalVelocity), r.Rotate(b.ExternalAngularVelocity)
	b.Torque = r.Rotate(b.Torque)
	for i := range b.Forces {
		f := &b.Forces[i]
		f.Point, f.Force = delta.Transform(f.Point), r.Rotate(f.Force)
	}
}

// Helpers have no attachment policy of their own. Use the largest allowance
// on their joint component, without borrowing from an unrelated assembly
// travelling in the same explicit group.
func (s *physicsAssemblyStage) helperPlacements(image p.Assembly, members map[p.BodyHandle]transferMember) []PhysicsPlacementPolicy {
	if s.tx.teleport || len(members) == len(image.Bodies) {
		return nil
	}
	parent := make([]int, len(image.Bodies))
	for i := range parent {
		parent[i] = i
	}
	root := func(i int) int {
		for i != parent[i] {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	for _, joint := range image.Joints {
		parent[root(joint.B)] = root(joint.A)
	}
	policies := make([]PhysicsPlacementPolicy, len(parent))
	for i, h := range s.from.Bodies {
		if m, ok := members[h]; ok {
			r := root(i)
			policies[r] = transferPlacement(policies[r], s.payload.agents[m.id].config.Placement)
		}
	}
	for i := range policies {
		policies[i] = policies[root(i)]
	}
	return policies
}

func (s *physicsAssemblyStage) admit(world p.AssemblyWorld, image p.Assembly, members map[p.BodyHandle]transferMember) error {
	tx := s.tx
	dst := tx.dst.physics
	if !matchesAssembly(image, s.to) {
		return p.ErrInvalid
	}
	if err := dst.world.Synchronize(); err != nil {
		return err
	}
	exclude := slices.Clone(s.to.Bodies)
	if tx.src == tx.dst {
		exclude = append(exclude, s.from.Bodies...)
	}
	for id := range tx.exclude {
		if r := tx.dst.replicas[id]; r != nil && r.local.source != nil && r.local.source.body != nil {
			exclude = append(exclude, r.local.handle)
		}
	}
	helpers := s.helperPlacements(image, members)
	for i, h := range s.to.Bodies {
		state, err := dst.world.Body(h)
		if err != nil {
			return err
		}
		d := image.Bodies[i].Description
		if !validPhysicsState(state) || state.Handle != h || state.Mode != d.Mode || state.Owner != d.Owner ||
			state.Enabled != d.Enabled || state.Pose.Position != d.Pose.Position || state.Anchor != state.Pose.Compose(d.Anchor) {
			return fmt.Errorf("%w: imported body %v differs from source", p.ErrInvalid, h)
		}
		policy := tx.placement
		m, attached := members[s.from.Bodies[i]]
		if !tx.teleport {
			if attached {
				policy = transferPlacement(PhysicsPlacementPolicy{}, s.payload.agents[m.id].config.Placement)
			} else {
				policy = helpers[i]
			}
		}
		clear, err := world.ValidateAssemblyPlacement(h, state.Pose, policy.MaxPenetration, exclude)
		if err != nil {
			return err
		}
		if !clear {
			return fmt.Errorf("golem: obstructed assembly body %v on Worker %d", h, tx.dst.id)
		}
		if d.Controller.Enabled && d.Enabled {
			probe, ok := world.(assemblySupportWorld)
			if !ok {
				return fmt.Errorf("%w: Worker %d backend %T lacks RefreshAssemblySupport", p.ErrUnsupported, tx.dst.id, world)
			}
			support, err := probe.RefreshAssemblySupport(h, exclude[len(s.to.Bodies):])
			if err != nil {
				return err
			}
			if !tx.teleport && s.payload.grounded[s.from.Bodies[i]] && !support.Grounded {
				return fmt.Errorf("golem: grounded assembly body %v lacks support on Worker %d", h, tx.dst.id)
			}
		}
		if attached {
			prior := s.payload.agents[m.id]
			next := *prior
			next.body, next.localAnchor = h, d.Anchor
			next.policyGeneration++
			previous := s.payload.actions[m.id]
			action, err := s.transferTrajectory(previous, &next, state)
			if err != nil {
				return err
			}
			s.bindings = append(s.bindings, assemblyBinding{prior, &next, previous, action})
		}
	}
	if len(s.bindings) != len(members) {
		return p.ErrStale
	}
	return nil
}

func (s *physicsAssemblyStage) transferTrajectory(old *physicsTrajectory, next *physicsAttachment, state p.BodyState) (*physicsTrajectory, error) {
	if old == nil {
		return nil, nil
	}
	if old.state.Token.Body != s.payload.agents[next.id].body || s.generation == math.MaxUint64 {
		return nil, p.ErrStale
	}
	action := *old
	action.request.Segments = slices.Clone(old.request.Segments)
	s.generation++
	action.state.Token = PhysicsTrajectoryToken{EntityID: next.id, Generation: s.generation, Body: next.body}
	if !action.active() {
		return &action, nil
	}
	if s.tx.teleport {
		action.state.Status, action.state.Reason = PhysicsTrajectoryCancelled, "teleported"
		return &action, nil
	}
	dst := s.tx.dst
	capability, ok := dst.physics.world.(p.PoseMotionWorld)
	if !ok || !capability.SupportsPoseMotion() {
		return nil, p.ErrUnsupported
	}
	profile := action.request.SafetyProfile
	if dst.navigation != nil && (profile == "" || dst.navigation.profileUnavailable(profile)) ||
		dst.navigation == nil && profile != "" {
		return nil, fmt.Errorf("%w: trajectory safety profile %q unavailable", p.ErrUnsupported, profile)
	}
	var segments []p.PoseMotionSegment
	from, elapsed := state.Pose, float32(0)
	for _, segment := range action.request.Segments {
		end := elapsed + segment.Duration
		if action.state.Elapsed < end {
			target := segment.Target.Compose(next.localAnchor.Inverse())
			segments = append(segments, p.PoseMotionSegment{From: from, Target: target, Delta: end - max(elapsed, action.state.Elapsed)})
			from = target
		}
		elapsed = end
	}
	if err := capability.ValidatePoseMotion(next.body, segments); err != nil {
		return nil, err
	}
	return &action, nil
}

func (s *physicsAssemblyStage) validate() error {
	dst := s.tx.dst.physics
	if _, err := assemblyBackend(s.tx.dst); err != nil {
		return err
	}
	if dst.world.Metrics().Revision != s.destinationRevision || dst.trajectoryGeneration != s.initialGeneration {
		return p.ErrStale
	}
	for _, binding := range s.bindings {
		id := binding.prior.id
		if dst.deletePending(id) {
			return p.ErrBusy
		}
		if s.tx.src == s.tx.dst {
			if dst.agents[id] == nil || dst.agents[id].body != binding.prior.body {
				return p.ErrStale
			}
		} else if dst.agents[id] != nil {
			return p.ErrBusy
		}
	}
	return nil
}

func (s *physicsAssemblyStage) rollback() error {
	dst := s.tx.dst
	var err error
	for _, h := range s.to.Bodies {
		err = errors.Join(err, dst.physics.world.DestroyBody(h, p.Deleted))
	}
	err = errors.Join(err, dst.physics.world.Synchronize())
	if err != nil {
		dst.fault = err
		dst.space0.faultServices(err)
	}
	return err
}

func (ps *physicsService) removeReplicaBody(body p.BodyHandle) error {
	if ps.retireEpoch == math.MaxUint64 {
		return p.ErrInvalid
	}
	var handles p.AssemblyHandles
	// Most replica exits have no outstanding commands. Only collect private
	// child identities when an earlier command could still refer to one.
	if len(ps.commands) != 0 {
		if err := ps.world.Synchronize(); err != nil {
			return err
		}
		var err error
		_, handles, err = ps.world.(p.AssemblyWorld).CaptureAssembly([]p.BodyHandle{body})
		if err != nil {
			return err
		}
		if len(handles.Bodies) != 1 || handles.Bodies[0] != body || len(handles.Joints) != 0 {
			return fmt.Errorf("%w: invalid physics replica assembly", p.ErrInvalid)
		}
	}
	if err := ps.world.DestroyBody(body, p.Teleported); err != nil {
		return err
	}
	if len(ps.commands) != 0 {
		ps.retire(body)
		ps.retireAssemblyChildren(handles)
	}
	return synchronizeRetired("Worker replica removal", []*physicsService{ps})
}

func (ps *physicsService) retireAssemblyChildren(handles p.AssemblyHandles) {
	epoch := ps.retireEpoch + 1
	for _, h := range handles.Joints {
		ps.retired[p.Handle(h)] = epoch
	}
	for _, h := range handles.Colliders {
		ps.retired[p.Handle(h)] = epoch
	}
	for _, h := range handles.RetiringShapes {
		ps.retired[p.Handle(h)] = epoch
	}
}

func (w *Worker) retireAssembly(from p.AssemblyHandles) {
	src := w.physics
	for _, h := range from.Bodies {
		if err := src.world.DestroyBody(h, p.Teleported); err != nil {
			w.fault = err
			src.space.faultServices(err)
			return
		}
		src.retire(h)
	}
	src.retireAssemblyChildren(from)
	if err := synchronizeRetired("Worker assembly transfer", []*physicsService{src}); err != nil {
		w.fault = err
	}
}

func (s *physicsAssemblyStage) commit() {
	dst := s.tx.dst.physics
	if s.tx.src == s.tx.dst {
		s.tx.dst.retireAssembly(s.from)
	}
	for _, b := range s.bindings {
		id := b.prior.id
		if s.tx.src == s.tx.dst {
			delete(dst.bodies, b.prior.body)
			delete(dst.trajectories, id)
		}
		dst.agents[id], dst.bodies[b.next.body] = b.next, id
		if b.action != nil {
			if dst.trajectories == nil {
				dst.trajectories = make(map[int64]*physicsTrajectory)
			}
			dst.trajectories[id] = b.action
		}
	}
	dst.trajectoryGeneration = s.generation
}

func (s *physicsAssemblyStage) after() {
	remap := PhysicsHandleRemap{Source: s.tx.src.id, Destination: s.tx.dst.id, from: s.from, to: s.to}
	for _, m := range s.tx.members {
		if receiver, ok := m.entity.(PhysicsTransferReceiver); ok {
			receiver.OnPhysicsTransfer(remap)
		}
	}
}
