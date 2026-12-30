package golem

import (
	"errors"
	"slices"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// Service handles and borrowed routes never leave the source Worker.
type parkedServices struct {
	id         uint64
	members    []int64
	fence      *authorityFence
	from       p.AssemblyHandles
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

func (w *Worker) parkServices(m *migration, d *transferPayload, fence *authorityFence) error {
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
	m.data = d // Retain original lifetimes if a subsequent park fails.
	if w.depart != nil {
		start := time.Now()
		for _, k := range tx.members {
			w.depart(k.entity, tx.dst.id)
		}
		w.recordCallbacks(time.Since(start))
	}
	if park.planar.Suspend != nil {
		if err = park.planar.Suspend(); err != nil {
			return err
		}
	}
	if a != nil {
		ps := w.physics
		if err = ps.world.(assemblyParkingWorld).ParkAssembly(a.from); err != nil {
			if errors.Is(err, p.ErrFaulted) || ps.world.Metrics().Fault != nil {
				w.failMigration(err)
			}
			if park.planar.Resume != nil {
				park.planar.Resume()
			}
			return err
		}
		if err = w.syncMigration(); err != nil {
			err = errors.Join(err, ps.world.(assemblyParkingWorld).ResumeAssembly(a.from))
			if park.planar.Resume != nil {
				park.planar.Resume()
			}
			return err
		}
		park.from = a.from // Handles are immutable after export.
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
			w.parked = make(map[uint64]*parkedServices)
			w.parkedMember = make(map[int64]*parkedServices)
		}
		// Allocate a retained record only for migrations with parked services.
		saved := park
		saved.id, saved.fence = m.id, fence
		saved.members = make([]int64, len(tx.members))
		w.parked[m.id] = &saved
		for i, k := range tx.members {
			saved.members[i] = k.id
			w.parkedMember[k.id] = &saved
		}
	}
	return nil
}

// A landing revokes the whole group's transit generation before callbacks.
// The claimant still owns the payload. Only use source-local handles here.
func (w *Worker) retireObsolete(id int64) {
	if park := w.parkedMember[id]; park != nil && park.fence.Load() {
		w.releasePark(park, false)
	}
}

func (w *Worker) releasePark(park *parkedServices, resume bool) {
	if park == nil {
		return
	}
	delete(w.parked, park.id)
	for _, id := range park.members {
		delete(w.parkedMember, id)
	}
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
	if len(park.from.Bodies) != 0 {
		ps := w.physics
		if err := ps.world.(assemblyParkingWorld).ResumeAssembly(park.from); err != nil {
			w.failMigration(err)
		} else if !resume {
			w.retireAssembly(park.from)
		} else {
			w.syncMigration()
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
		if resume && w.fault == nil {
			n.agents[a.id] = a
			n.order = append(n.order, a.id)
			if a.requesting {
				a.requesting = false
				a.needsPath = a.state.HasDestination
			}
		} else {
			n.releaseRoute(a)
		}
	}
}

func (w *Worker) finishPark(m *migration, resume bool) {
	w.releasePark(w.parked[m.id], resume)
	if resume {
		for _, r := range m.data.routes {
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
		return nil, errors.Join(err, d.rollback(stages))
	}
	if planar.commit != nil || planar.validate != nil {
		stages = append(stages, planar)
	}
	assembly, err := d.assembly.stage(d.tx)
	if err != nil {
		return nil, errors.Join(err, d.rollback(stages))
	}
	if assembly.commit != nil {
		stages = append(stages, assembly)
	}
	for _, r := range d.routes {
		stage, err := r.prepare(d)
		if err != nil {
			return nil, errors.Join(err, d.rollback(stages))
		}
		stages = append(stages, stage)
	}
	if err := stages.validate(); err != nil {
		return nil, errors.Join(err, d.rollback(stages))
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
	unchanged, err := dst.navigationLanding(cfg, pos)
	if err != nil {
		return transferStage{}, err
	}
	return transferStage{validate: func() error {
		if !unchanged() {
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

// A failed undo or publication invalidates subsequent gameplay and saves.
// Keep the first cause even when independent cleanup also fails.
func (w *Worker) failMigration(err error) {
	if err == nil {
		return
	}
	if w.fault == nil {
		w.fault = err
	}
	w.space0.faultServices(err)
}

func (w *Worker) syncMigration() error {
	if w.physics != nil {
		if err := w.physics.world.Synchronize(); err != nil {
			w.failMigration(err)
			return err
		}
	}
	return nil
}

func (d *transferPayload) rollback(stages transferStages) error {
	err := stages.rollback()
	d.tx.dst.failMigration(err)
	return err
}

func (w *Worker) navigationLanding(cfg NavigationAgentConfig, pos p.Vec3) (func() bool, error) {
	n := w.navigation
	if n == nil || !w.NavigationReady().Ready || n.profileUnavailable(cfg.Profile) {
		return nil, p.ErrBusy
	}
	revision := n.backend.CurrentRevision(cfg.Profile)
	if revision == 0 {
		return nil, p.ErrBusy
	}
	if err := w.checkNavigationLanding(cfg, pos); err != nil {
		return nil, err
	}
	return func() bool { return n.backend.CurrentRevision(cfg.Profile) == revision }, nil
}
