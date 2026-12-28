package golem

import (
	"errors"
	"slices"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// Only the destination calls adopt. It owns both execution slots throughout
// the transaction, including all callbacks. A local teleport needs one slot.
func (dst *Worker) adopt(h *handoff) (err error) {
	src := h.source
	if err = src.checkSpaceMutable("handoff"); err != nil {
		return err
	}
	if dst != src {
		if err = dst.checkSpaceMutable("handoff"); err != nil {
			return err
		}
	}
	if err = h.validate(dst); err != nil {
		return err
	}
	src.transferring = true
	dst.transferring = true
	defer func() {
		src.finishTransfer()
		if src != dst {
			dst.finishTransfer()
		}
	}()
	tx, err := h.plan(dst)
	if err != nil {
		return err
	}
	seeds, err := tx.captureSurroundings()
	if err != nil {
		return err
	}
	// Capture intent before backend preparation. On commit, install it after
	// any body detachments, which may themselves retire the old navigation.
	navigation, err := prepareTransferNavigation(tx)
	if err != nil {
		return err
	}
	var stages transferStages
	committed := false
	defer func() {
		if !committed {
			if cleanup := stages.rollback(); cleanup != nil {
				dst.fault = cleanup
				err = errors.Join(err, cleanup)
			}
		}
	}()
	// A standalone body on an ordinary server can teleport in place.
	// Preserve its handle even when the world lacks assembly support.
	prepare3D := transfer3D.prepare
	var inPlace *physicsAttachment
	if tx.teleport && !src.Partitioned() && !h.component.grouped() && src.physics != nil {
		inPlace = src.physics.agents[h.id]
		if inPlace != nil {
			prepare3D = nil
		}
	}
	for _, prepare := range [...]func(*workerTransfer) (transferStage, error){
		prepareLegacyCollision, transfer2D.prepare, prepare3D, prepareContactTransfer,
	} {
		if prepare == nil {
			continue
		}
		stage, err := prepare(tx)
		if err != nil {
			return err
		}
		stages = append(stages, stage)
	}
	stages = append(stages, navigation)
	if err = stages.validate(); err != nil {
		return err
	}
	if err = h.validate(dst); err != nil {
		return err
	}
	if len(src.transferDeletes) > 0 || len(dst.transferDeletes) > 0 {
		return ErrAuthority
	}
	if inPlace != nil {
		pose := tx.members[0].to.Compose(inPlace.localAnchor.Inverse())
		if err := src.physics.validatePlacement(inPlace.body, pose, tx.placement); err != nil {
			return err
		}
		if err := src.physics.commitTeleportBody(h.id, inPlace, pose); err != nil {
			return err
		}
	}
	if src != dst {
		src.notifying, dst.notifying = tx, tx
		defer tx.finishNotifications()
		if src.depart != nil {
			for _, m := range tx.members {
				src.depart(m.entity, dst.id)
			}
		}
	}

	// No gameplay callback may see intermediate state. In particular removing a
	// body can detach a traversal, whose cancellation must wait for publication.
	committed = true
	var deferred *navigationService
	if n := src.navigation; n != nil && n.frameCallbacks == nil {
		deferred = n
		n.frameCallbacks = []func(){}
	}
	if src != dst {
		for _, m := range tx.members {
			if err := dst.dropReplica(m.id, false); err != nil {
				dst.fault = err
			}
		}
	}
	stages.commit()
	tx.moveFootprint()
	if src != dst {
		tx.moveEntities()
		tx.publishReplicas()
		if err := tx.installSurroundings(seeds); err != nil {
			dst.fault = err
		}
		h.release()
	} else {
		tx.applyPoses()
	}
	var callbacks []func()
	if deferred != nil {
		callbacks = deferred.frameCallbacks
		deferred.frameCallbacks = nil
	}
	src.transferring = false
	dst.transferring = false
	stages.after()
	for _, fn := range callbacks {
		fn()
	}
	if src != dst && dst.arrive != nil {
		for _, m := range tx.members {
			dst.arrive(m.entity, src.id)
		}
	}
	return nil
}

// A departure can hand game data to a later arrival. Keep the entire
// group live through remap, navigation and arrival callbacks. Other
// operations on the newly installed entities remain available.
func (tx *workerTransfer) finishNotifications() {
	tx.src.notifying, tx.dst.notifying = nil, nil
	for _, d := range tx.deletions {
		// OnRemove can replace an ID before a second deletion is drained.
		if a := tx.dst.gateway.authority(d.id); a.worker == tx.dst && a.lifetime == d.lifetime {
			tx.dst.DeleteEntity(d.id)
		}
	}
}

func (h *handoff) validate(dst *Worker) error {
	src := h.source
	if src.fault != nil || dst.fault != nil {
		return p.ErrFaulted
	}
	c, err := src.resolveGroup(h.id, nil)
	if err != nil {
		return err
	}
	if c.lead != h.id || c.anchored || c.physical != h.component.physical || !slices.Equal(c.members, h.component.members) {
		return ErrAuthority
	}
	for _, m := range c.members {
		if src != dst {
			if src.outgoing[m.id] != h {
				return ErrAuthority
			}
			if _, exists := dst.Get(m.id); exists {
				return ErrAuthority
			}
		}
		if src.physics.deletePending(m.id) || src.navigation != nil && src.navigation.deleting[m.id] {
			return p.ErrBusy
		}
	}
	return nil
}

func (tx *workerTransfer) moveEntities() {
	src, dst := tx.src, tx.dst
	changes := make([]authorityChange, len(tx.members))
	ids := make([]int64, len(tx.members))
	for i, m := range tx.members {
		q := m.point()
		exit := !m.entity.IsGlobal() && !src.seesLanding(q)
		ids[i] = m.id
		changes[i] = dst.nextAuthority(m.id, src.gateway.authority(m.id), q)
		src.interestMu.Lock()
		owner, owned := src.reg.Owner(m.id)
		group := src.visibility.EntityGroup(m.id)
		src.visibility.RemoveEntity(m.id)
		src.reg.Withdraw(m.id, exit)
		src.interestMu.Unlock()
		if owned {
			mustAdopt(dst.reg.AddProvisional(m.entity, owner))
		} else {
			mustAdopt(dst.reg.AddProvisional(m.entity))
		}
		dst.SetEntityVisibilityGroup(m.id, group)
	}
	mustAdopt(dst.reg.CommitProvisional(ids...))
	for _, m := range tx.members {
		if g := src.groups[m.id]; g != nil {
			src.clearGroup(g)
			dst.installGroup(g)
		}
		dst.moveSession(src, m.id)
	}
	tx.applyPoses()
	dst.gateway.publishAuthority(changes)
	for _, m := range tx.members {
		if b, ok := m.entity.(ServerBinder); ok {
			b.BindServer(dst.Server)
		}
	}
}

// Preserve past subscriptions through a transfer, including an unsent exit.
// The next publish must send a baseline even if the entity did not move.
func (tx *workerTransfer) publishReplicas() {
	src, dst := tx.src, tx.dst
	for _, m := range tx.members {
		a := dst.gateway.authority(m.id)
		pub := src.published[m.id]
		delete(src.published, m.id)
		if pub == nil {
			pub = &publication{}
		}
		pub.peers.set(dst.id, false)
		pub.generation = a.generation
		pub.visited = 0
		pub.last = nil
		pub.retry = peerSet{}
		dst.published[m.id] = pub
		if m.entity.IsGlobal() || src.seesLanding(a.landing) {
			sample, err := dst.capture(m.entity, a.generation, nil)
			if err == nil {
				err = src.acceptSample(sample, a.revoked)
			}
			if err != nil {
				dst.fault = err
			}
			pub.peers.set(src.id, true)
		}
	}
}

// The destination takes ownership of stable intent only. Local navigation
// views, path queries and active traversal handles cannot cross Workers.
func prepareTransferNavigation(tx *workerTransfer) (transferStage, error) {
	src, dst := tx.src, tx.dst
	var checks []func() bool
	var commits []func()
	for _, m := range tx.members {
		id := m.id
		if n := src.navigation; n != nil && n.agents[id] != nil {
			agent := n.agents[id]
			cfg := agent.config
			if cfg.StagedPhysics && dst.physics != nil && !src.space0.physicsAttached(id) {
				return transferStage{}, p.ErrUnsupported
			}
			if (len(checks) == 0 && !dst.NavigationReady().Ready) || dst.navigation.profileUnavailable(cfg.Profile) {
				return transferStage{}, p.ErrBusy
			}
			revision := dst.navigation.backend.CurrentRevision(cfg.Profile)
			if revision == 0 {
				return transferStage{}, p.ErrBusy
			}
			if err := dst.checkNavigationLanding(cfg, m.to.Position); err != nil {
				return transferStage{}, err
			}
			checks = append(checks, func() bool {
				return n.agents[id] == agent && dst.navigation.backend.CurrentRevision(cfg.Profile) == revision
			})
			state := agent.state
			commits = append(commits, func() {
				n.detach(id)
				dst.navigation.addAgent(id, cfg)
				if !tx.teleport && state.HasDestination {
					a := dst.navigation.agents[id]
					a.state.HasDestination = true
					a.state.Destination = state.Destination
					a.state.Mode = NavigationPending
					a.needsPath = true
				}
			})
		}
		if path := src.paths[id]; path != nil {
			var route []NavPoint
			if !tx.teleport && len(path.path) > 0 {
				var ok bool
				route, ok = dst.FindPath(float64(m.to.Position.X), float64(m.to.Position.Y), path.goal.X, path.goal.Y)
				if !ok {
					return transferStage{}, p.ErrUnsupported
				}
				route = slices.Clone(route)
			}
			commits = append(commits, func() {
				delete(src.paths, id)
				path.ResetPath()
				path.srv = dst.Server
				path.pathMoveGen = 0
				if len(route) > 0 {
					path.path = route
					dst.paths[id] = path
				}
			})
		}
	}
	if len(commits) == 0 {
		return transferStage{}, nil
	}
	return transferStage{
		validate: func() error {
			for _, check := range checks {
				if !check() {
					return p.ErrBusy
				}
			}
			return nil
		},
		commit: func() {
			for _, commit := range commits {
				commit()
			}
		},
	}, nil
}
