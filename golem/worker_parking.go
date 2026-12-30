package golem

import (
	"errors"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// Service handles and borrowed routes never leave the source Worker.
type parkedServices struct {
	planar     collision.Parking
	detector   []func()
	bodies     []*physicsAttachment
	actions    map[int64]*physicsTrajectory
	navigation []*navigationAgent
}
type routeIntent struct {
	id     int64
	config NavigationAgentConfig
	state  NavigationState
	path   *NavAgent
}

func (w *Worker) parkServices(m *migration, d *transferPayload) error {
	tx := d.tx
	a, err := exportAssembly(tx)
	if err != nil {
		return err
	}
	d.assembly = a
	var park parkedServices
	park.detector, err = d.exportDetectors()
	if err != nil {
		return err
	}
	park.planar, err = d.exportPlanar()
	if err != nil {
		return err
	}
	if w.depart != nil {
		for _, k := range tx.members {
			w.depart(k.entity, tx.dst.id)
		}
	}
	var suspended bool
	defer func() {
		if !suspended && w.returned != nil {
			for _, k := range tx.members {
				w.returned(k.entity, tx.dst.id, err)
			}
		}
	}()
	if park.planar.Suspend != nil {
		if err = park.planar.Suspend(); err != nil {
			return err
		}
	}
	if a != nil {
		ps := w.physics
		if err = ps.world.(assemblyParkingWorld).ParkAssembly(a.from); err != nil {
			if park.planar.Resume != nil {
				park.planar.Resume()
			}
			return err
		}
		park.actions = make(map[int64]*physicsTrajectory)
		for id := range a.agents {
			b := ps.agents[id]
			park.bodies = append(park.bodies, b)
			park.actions[id] = ps.trajectories[id]
			delete(ps.bodies, b.body)
			delete(ps.agents, id)
			delete(ps.trajectories, id)
		}
		for _, h := range a.from.Bodies {
			ps.retire(h)
		}
		ps.retireAssemblyChildren(a.from)
		ps.retireEpoch++
	}
	suspended = true
	if ps := w.physics; ps != nil && ps.contactHistory != nil {
		d.contacts = newPhysicsContactHistory()
		tx.shiftPhysicsContacts(ps.contactHistory, d.contacts)
	}
	for _, k := range tx.members {
		if n := w.navigation; n != nil && n.agents[k.id] != nil {
			agent := n.agents[k.id]
			d.routes = append(d.routes, routeIntent{id: k.id, config: agent.config, state: agent.state})
			n.parkAgent(k.id)
			park.navigation = append(park.navigation, agent)
		}
		if path := w.paths[k.id]; path != nil {
			delete(w.paths, k.id)
			path.srv = nil
			d.routes = append(d.routes, routeIntent{id: k.id, path: path})
		}
	}
	if a != nil || len(park.navigation) > 0 || park.planar.Retire != nil || len(park.detector) > 0 {
		if w.parked == nil {
			w.parked = make(map[uint64]parkedServices)
		}
		w.parked[m.id] = park
	}
	return nil
}

func (w *Worker) finishPark(m *migration, resume bool) {
	d := m.data
	park := w.parked[m.id]
	delete(w.parked, m.id)
	if resume {
		if park.planar.Resume != nil {
			park.planar.Resume()
		}
	} else {
		if park.planar.Retire != nil {
			park.planar.Retire()
		}
		for _, retire := range park.detector {
			retire()
		}
	}
	if a := d.assembly; a != nil {
		ps := w.physics
		if err := ps.world.(assemblyParkingWorld).ResumeAssembly(a.from); err != nil {
			w.fault = err
			ps.space.faultServices(err)
			return
		}
		if !resume {
			w.retireAssembly(a.from)
		} else {
			for _, b := range park.bodies {
				ps.bodies[b.body], ps.agents[b.id] = b.id, b
				if tr := park.actions[b.id]; tr != nil {
					ps.trajectories[b.id] = tr
				}
			}
		}
	}
	for _, a := range park.navigation {
		n := w.navigation
		if resume {
			n.agents[a.id] = a
			n.order = append(n.order, a.id)
			if a.requesting {
				a.requesting = false
				a.needsPath = a.state.HasDestination
			}
		} else {
			n.cancelTraversal(a, "agent migrated")
			n.releaseRoute(a)
		}
	}
	if resume {
		for _, r := range d.routes {
			if r.path != nil {
				r.path.srv = w.Server
				w.paths[r.id] = r.path
			}
		}
	}
}

func (d *transferPayload) stageServices() (transferStages, error) {
	var stages transferStages
	detector, err := d.stageDetectors()
	if err != nil {
		return nil, err
	}
	if detector.commit != nil {
		stages = append(stages, detector)
	}
	planar, err := d.stagePlanar(nil)
	if err != nil {
		return nil, errors.Join(err, stages.rollback())
	}
	if planar.commit != nil || planar.validate != nil {
		stages = append(stages, planar)
	}
	assembly, err := d.assembly.stage(d.tx)
	if err != nil {
		return nil, errors.Join(err, stages.rollback())
	}
	if assembly.commit != nil {
		stages = append(stages, assembly)
	}
	for _, r := range d.routes {
		stage, err := r.prepare(d)
		if err != nil {
			return nil, errors.Join(err, stages.rollback())
		}
		stages = append(stages, stage)
	}
	if err := stages.validate(); err != nil {
		return nil, errors.Join(err, stages.rollback())
	}
	return stages, nil
}

func (r routeIntent) prepare(d *transferPayload) (transferStage, error) {
	tx := d.tx
	dst := tx.dst
	i := slices.IndexFunc(tx.members, func(k transferMember) bool { return k.id == r.id })
	pos := tx.members[i].to.Position
	if path := r.path; path != nil {
		var route []NavPoint
		if !tx.teleport && len(path.path) > 0 {
			points, ok := dst.FindPath(float64(pos.X), float64(pos.Y), path.goal.X, path.goal.Y)
			if !ok {
				return transferStage{}, p.ErrUnsupported
			}
			route = slices.Clone(points)
		}
		return transferStage{commit: func() {
			path.path, path.srv, path.pathMoveGen = route, dst.Server, 0
			path.velX, path.velY = 0, 0
			if len(route) > 0 {
				dst.paths[r.id] = path
			}
		}}, nil
	}
	cfg := r.config
	if cfg.StagedPhysics && dst.physics != nil && (d.assembly == nil || d.assembly.agents[r.id] == nil) {
		return transferStage{}, p.ErrUnsupported
	}
	if dst.navigation == nil || !dst.NavigationReady().Ready || dst.navigation.profileUnavailable(cfg.Profile) {
		return transferStage{}, p.ErrBusy
	}
	revision := dst.navigation.backend.CurrentRevision(cfg.Profile)
	if revision == 0 {
		return transferStage{}, p.ErrBusy
	}
	if err := dst.checkNavigationLanding(cfg, pos); err != nil {
		return transferStage{}, err
	}
	return transferStage{validate: func() error {
		if dst.navigation.backend.CurrentRevision(cfg.Profile) != revision {
			return p.ErrStale
		}
		return nil
	}, commit: func() {
		dst.navigation.addAgent(r.id, cfg)
		if !tx.teleport && r.state.HasDestination {
			a := dst.navigation.agents[r.id]
			a.state.HasDestination = true
			a.state.Destination = r.state.Destination
			a.state.Mode = NavigationPending
			a.needsPath = true
		}
	}}, nil
}
