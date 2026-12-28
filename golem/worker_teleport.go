package golem

import (
	"fmt"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// AuthorityRotation optionally binds a non-physics entity's orientation to
// group teleports. The setter must only update data. Planar entities use a
// quaternion about +Z. A physical anchor takes precedence when present.
type AuthorityRotation interface {
	AuthorityRotation() p.Quat
	SetAuthorityRotation(p.Quat)
}

func (w *Worker) transferPose(e Entity) (p.Pose, error) {
	id := e.EntityID()
	for _, adapter := range [...]*transferAdapter{&transfer3D, &transfer2D} {
		if adapter.pose != nil {
			pose, found, err := adapter.pose(w, id)
			if err != nil || found {
				return pose, err
			}
		}
	}
	if ps := w.physics; ps != nil && ps.agents[id] != nil {
		state, err := w.PhysicsBody(id)
		return state.Anchor, err
	}
	pose := p.Identity()
	if v, ok := e.(AuthorityRotation); ok {
		pose.Rotation = v.AuthorityRotation()
	}
	if v, ok := e.(registry.Spatial3DEntity); ok {
		pose.Position.X, pose.Position.Y, pose.Position.Z = v.Position3D()
	} else {
		pose.Position.X, pose.Position.Y = e.Position()
	}
	return pose, nil
}

func (m *transferMember) point() Point {
	return targetPoint(m.entity, TeleportTarget{Position: m.to.Position})
}

func (h *handoff) plan(dst *Worker) (*workerTransfer, error) {
	tx := &workerTransfer{src: h.source, dst: dst, lead: h.id, teleport: h.target != nil, transform: p.Identity(),
		members: make([]transferMember, len(h.component.members)), exclude: make(map[int64]bool, len(h.component.members))}
	var anchor p.Pose
	for i, key := range h.component.members {
		e, ok := tx.src.Get(key.id)
		if !ok {
			return nil, ErrAuthority
		}
		from, err := tx.src.transferPose(e)
		if err != nil {
			return nil, err
		}
		if !from.Position.Valid() || !from.Rotation.Valid() {
			return nil, p.ErrInvalid
		}
		if key.id == tx.lead {
			anchor = from
		}
		tx.members[i] = transferMember{id: key.id, entity: e, lifetime: key.lifetime, generation: key.generation, from: from, to: from}
		tx.exclude[key.id] = true
	}
	if t := h.target; t != nil {
		tx.placement = t.Placement
		if t.Rotation != (p.Quat{}) && t.Rotation != anchor.Rotation {
			tx.transform.Rotation = t.Rotation.Mul(anchor.Rotation.Conjugate())
		}
		tx.transform.Position = t.Position.Sub(tx.transform.Rotation.Rotate(anchor.Position))
		for i := range tx.members {
			m := &tx.members[i]
			// Work relative to the old lead to avoid losing small offsets when
			// teleporting from large coordinates. Keep the requested lead exact.
			m.to.Position = t.Position.Add(tx.transform.Rotation.Rotate(m.from.Position.Sub(anchor.Position)))
			m.to.Rotation = tx.transform.Rotation.Mul(m.from.Rotation)
			if m.id == tx.lead && t.Rotation != (p.Quat{}) {
				m.to.Rotation = t.Rotation
			}
			if !m.to.Position.Valid() || !m.to.Rotation.Valid() {
				return nil, p.ErrInvalid
			}
			if _, spatial := m.entity.(registry.Spatial3DEntity); !spatial && (m.to.Rotation.X != 0 || m.to.Rotation.Y != 0) {
				return nil, fmt.Errorf("%w: non-planar rotation for entity %d", p.ErrUnsupported, m.id)
			}
		}
	}
	for i := range tx.members {
		m := &tx.members[i]
		point := m.point()
		site, ok := dst.partition.Locate(point)
		if !ok || (m.id == tx.lead && site != dst.id) {
			return nil, fmt.Errorf("%w: invalid landing for entity %d", ErrAuthority, m.id)
		}
		if dst.admission != nil {
			if err := dst.admission(m.id, point); err != nil {
				return nil, err
			}
		}
	}
	return tx, nil
}

func (tx *workerTransfer) applyPoses() {
	for _, m := range tx.members {
		if tx.teleport {
			if ps := tx.dst.physics; ps == nil || ps.agents[m.id] == nil {
				setTarget(m.entity, TeleportTarget{Position: m.to.Position})
				if v, ok := m.entity.(AuthorityRotation); ok {
					v.SetAuthorityRotation(m.to.Rotation)
				}
			}
			if b, ok := m.entity.(registry.StateRevisionBumper); ok {
				b.BumpStateRevision()
			}
		}
		tx.dst.finishServices(m.entity)
	}
}
