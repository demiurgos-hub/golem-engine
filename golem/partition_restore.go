package golem

import (
	"errors"
	"fmt"
	"maps"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func (s *Server) loadPartitionSnapshot(path, fingerprint string, restore func(snapshot.Record) (Entity, error), strict bool) error {
	if err := s.beginPartitionRestore(strict); err != nil {
		return err
	}
	defer s.endPartitionRestore()
	data, err := readSnapshotFile(path)
	if err != nil {
		return err
	}
	return s.restorePartition(data, fingerprint, restore, strict)
}

// Exclude Run, other loads and pre-Run captures without keeping lifeMu over
// game callbacks. A callback can query the lifecycle without deadlocking.
func (s *Server) beginPartitionRestore(strict bool) error {
	if s.worker != nil {
		return ErrPartitioned
	}
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.life != lifecycleCreated || !s.preRunCaptureMu.TryLock() {
		return errors.New("snapshot: partitioned restoration requires idle startup before Run")
	}
	defer s.preRunCaptureMu.Unlock()
	for _, w := range s.gateway.workers {
		if strict && w.anyPhysics() {
			return fmt.Errorf("snapshot: strict entity restoration unavailable with physics on Worker %d", w.id)
		}
		if err := w.entitySetupAllowed(); err != nil {
			return err
		}
	}
	if err := s.gateway.validateWorkers(); err != nil {
		return err
	}
	s.life = lifecycleRestoring
	return nil
}

func (s *Server) endPartitionRestore() {
	s.lifeMu.Lock()
	s.life = lifecycleCreated
	s.lifeMu.Unlock()
}

type restoredEntity struct {
	id     int64
	name   string
	point  Point
	entity Entity
	worker *Worker
	claim  authority
}

func (s *Server) restorePartition(data []byte, fingerprint string, restore func(snapshot.Record) (Entity, error), strict bool) error {
	if restore == nil {
		return errors.New("snapshot: missing restore callback")
	}
	records, links, commit, err := s.decodeSnapshot(data, fingerprint)
	if err != nil {
		return err
	}
	g := s.gateway
	byID := make(map[int64]*restoredEntity, len(records))
	entries := make([]restoredEntity, 0, len(records))
	var highest int64
	for _, rec := range records {
		e, err := restore(rec)
		if err != nil {
			if !strict {
				continue
			}
			return fmt.Errorf("snapshot: restoring entity %d (%s): %w", rec.EntityID, rec.TypeName, err)
		}
		if nilSetupEntity(e) || e.EntityID() != rec.EntityID || e.TypeName() != rec.TypeName {
			return fmt.Errorf("snapshot: invalid restored identity for entity %d (%s)", rec.EntityID, rec.TypeName)
		}
		if g.authority(rec.EntityID).worker != nil {
			return fmt.Errorf("snapshot: entity %d already registered", rec.EntityID)
		}
		pt := entityPoint(e)
		owner, ok := g.partition.Locate(pt)
		if !ok {
			return fmt.Errorf("snapshot: entity %d at %v is outside partition bounds or invalid", rec.EntityID, pt)
		}
		entries = append(entries, restoredEntity{id: rec.EntityID, name: rec.TypeName, point: pt, entity: e, worker: g.workers[owner]})
		byID[rec.EntityID] = &entries[len(entries)-1]
		highest = max(highest, rec.EntityID)
	}
	// Only surviving leads override the destination of a restored member.
	for _, link := range links {
		if lead, member := byID[link.Lead], byID[link.Member]; lead != nil && member != nil {
			member.worker = lead.worker
		}
	}
	if strict {
		if err := g.publishRestored(entries); err != nil {
			return err
		}
		g.advanceEntityCounter(highest)
	} else {
		// OnSpawn may allocate IDs or delete and replace its own entity.
		g.advanceEntityCounter(highest)
		for i := range entries {
			r := &entries[i]
			err := r.worker.CreateEntityWithSetup(r.entity, func(e Entity) (func() error, error) {
				if e.EntityID() != r.id || e.TypeName() != r.name || entityPoint(e) != r.point {
					return nil, fmt.Errorf("snapshot: identity or position changed while binding entity %d", r.id)
				}
				r.claim = g.authority(r.id)
				return nil, nil
			})
			if err != nil {
				return fmt.Errorf("snapshot: restoring entity %d (%s): %w", r.id, r.name, err)
			}
		}
	}
	if err := g.restoreLinks(byID, links, strict); err != nil {
		return err
	}
	commit()
	return nil
}

func (g *Gateway) restoreLinks(entries map[int64]*restoredEntity, links []snapshot.AuthorityLink, strict bool) error {
	groups := make(map[int64]*authorityGroup)
	for _, link := range links {
		lead, member := entries[link.Lead], entries[link.Member]
		if lead == nil || member == nil || g.authority(lead.id).lifetime != lead.claim.lifetime || g.authority(member.id).lifetime != member.claim.lifetime {
			continue
		}
		if !strict {
			w := lead.worker
			if prior := w.groups[lead.id]; prior != nil && prior.lead != lead.id {
				continue
			}
			if prior := w.groups[member.id]; prior != nil && prior.lead != lead.id {
				continue
			}
		}
		group := groups[lead.id]
		if group == nil {
			group = &authorityGroup{lead: lead.id, lifetimes: map[int64]uint64{lead.id: lead.claim.lifetime}}
			groups[lead.id] = group
		}
		group.lifetimes[member.id] = member.claim.lifetime
	}
	for _, group := range groups {
		w := entries[group.lead].worker
		// Strict restoration has fresh IDs, validated links and no gameplay
		// callbacks. Ordinary spawn hooks may already have established links.
		if strict {
			w.installGroup(group)
		} else {
			if current := w.groups[group.lead]; current != nil {
				maps.Copy(group.lifetimes, current.lifetimes)
			}
			members := make([]int64, 0, len(group.lifetimes)-1)
			for id := range group.lifetimes {
				if id != group.lead {
					members = append(members, id)
				}
			}
			if err := w.SetAuthorityGroup(group.lead, members...); err != nil {
				return fmt.Errorf("snapshot: restoring group %d: %w", group.lead, err)
			}
		}
	}
	// Spawn hooks can create outlying members absent from the file.
	for _, w := range g.workers {
		for id := range w.groups {
			e, ok := w.Get(id)
			if !ok {
				continue
			}
			q := entityPoint(e)
			if site, ok := g.partition.Locate(q); ok && site != w.id {
				w.footprint.include(id, q)
			}
		}
		w.publishFootprint()
	}
	return nil
}

func (g *Gateway) publishRestored(entries []restoredEntity) error {
	batches := make([]registry.ProvisionalBatch, len(g.workers))
	for i, w := range g.workers {
		batches[i].Registry = w.reg
	}
	staged := 0
	committed := false
	defer func() {
		if committed {
			return
		}
		for i := staged - 1; i >= 0; i-- {
			r := &entries[i]
			r.worker.space0.unregisterCollider(r.entity, r.id)
			r.worker.reg.DiscardProvisional(r.id)
			g.audiences.retire(r.id, r.claim.lifetime)
			g.owners.CompareAndDelete(r.id, r.claim)
		}
	}()
	for i := range entries {
		r := &entries[i]
		w := r.worker
		if b, ok := r.entity.(ServerBinder); ok {
			b.BindServer(w.Server)
		}
		if r.entity.EntityID() != r.id || r.entity.TypeName() != r.name || entityPoint(r.entity) != r.point {
			return fmt.Errorf("snapshot: identity or position changed while binding entity %d", r.id)
		}
		add, err := w.planColliderAdd(&w.space0, r.entity)
		if err != nil {
			return fmt.Errorf("snapshot: %w", err)
		}
		if err := w.reserveAuthority(r.id); err != nil {
			return err
		}
		r.claim = g.authority(r.id)
		if err := w.reg.AddProvisional(r.entity); err != nil {
			g.owners.CompareAndDelete(r.id, r.claim)
			return err
		}
		g.audiences.claim(r.id, r.claim.lifetime)
		staged++
		w.space0.applyColliderAdd(r.id, add)
		batches[w.id].IDs = append(batches[w.id].IDs, r.id)
	}
	if err := registry.CommitProvisionalBatches(batches); err != nil {
		return err
	}
	committed = true
	return nil
}
