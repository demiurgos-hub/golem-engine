package golem

import (
	"errors"
	"slices"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// teleportLocal keeps ordinary and same-site moves entirely on this tick.
func (w *Worker) teleportLocal(h *handoff) (err error) {
	if err = w.checkSpaceMutable("teleport"); err != nil {
		return err
	}
	if err = h.validate(); err != nil {
		return err
	}
	w.transferring = true
	defer w.finishTransfer()
	tx, err := h.plan(w)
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
				w.failMigration(cleanup)
				err = errors.Join(err, cleanup)
			}
		}
	}()
	// A standalone body on an ordinary server can teleport in place.
	// Preserve its handle even when the world lacks assembly support.
	prepare3D := transfer3D.prepare
	var inPlace *physicsAttachment
	if tx.teleport && !w.Partitioned() && !h.component.grouped() && w.physics != nil {
		inPlace = w.physics.agents[h.id]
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
	if err = h.validate(); err != nil {
		return err
	}
	if len(w.transferDeletes) > 0 {
		return ErrAuthority
	}
	if inPlace != nil {
		pose := tx.members[0].to.Compose(inPlace.localAnchor.Inverse())
		if err := w.physics.validatePlacement(inPlace.body, pose, tx.placement); err != nil {
			return err
		}
		if err := w.physics.commitTeleportBody(h.id, inPlace, pose); err != nil {
			return err
		}
	}
	// No gameplay callback may see intermediate state. In particular removing a
	// body can detach a traversal, whose cancellation must wait for publication.
	committed = true
	var deferred *navigationService
	if n := w.navigation; n != nil && n.frameCallbacks == nil {
		deferred = n
		n.frameCallbacks = []func(){}
	}
	stages.commit()
	tx.moveFootprint()
	tx.applyPoses()
	var callbacks []func()
	if deferred != nil {
		callbacks = deferred.frameCallbacks
		deferred.frameCallbacks = nil
	}
	w.transferring = false
	if w.fault != nil {
		return w.fault
	}
	stages.after()
	for _, fn := range callbacks {
		fn()
	}
	return nil
}
func (h *handoff) validate() error {
	w := h.source
	if w.fault != nil {
		return p.ErrFaulted
	}
	c, err := w.resolveGroup(h.id, nil)
	if err != nil {
		return err
	}
	if c.lead != h.id || c.anchored || c.physical != h.component.physical || !slices.Equal(c.members, h.component.members) {
		return ErrAuthority
	}
	for _, m := range c.members {
		if w.physics.deletePending(m.id) || w.navigation != nil && w.navigation.deleting[m.id] {
			return p.ErrBusy
		}
	}
	return nil
}

// Local teleports invalidate an existing route after placement succeeds.
func prepareTransferNavigation(tx *workerTransfer) (transferStage, error) {
	w := tx.dst
	var checks []func() bool
	var commits []func()
	for _, m := range tx.members {
		id := m.id
		if n := w.navigation; n != nil && n.agents[id] != nil {
			agent := n.agents[id]
			cfg := agent.config
			if cfg.StagedPhysics && w.physics != nil && !w.space0.physicsAttached(id) {
				return transferStage{}, p.ErrUnsupported
			}
			if (len(checks) == 0 && !w.NavigationReady().Ready) || w.navigation.profileUnavailable(cfg.Profile) {
				return transferStage{}, p.ErrBusy
			}
			revision := w.navigation.backend.CurrentRevision(cfg.Profile)
			if revision == 0 {
				return transferStage{}, p.ErrBusy
			}
			if err := w.checkNavigationLanding(cfg, m.to.Position); err != nil {
				return transferStage{}, err
			}
			checks = append(checks, func() bool {
				return n.agents[id] == agent && w.navigation.backend.CurrentRevision(cfg.Profile) == revision
			})
			commits = append(commits, func() { n.detach(id); n.addAgent(id, cfg) })
		}
		if path := w.paths[id]; path != nil {
			commits = append(commits, path.ResetPath)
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
