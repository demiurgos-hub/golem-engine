package golem

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
)

// ErrAuthorityGroup reports conflicting membership or an individual move
// that would split an authority group or detach a fixed assembly.
var ErrAuthorityGroup = errors.New("golem: invalid authority group operation")

// Only explicit links are retained. Physical connectivity is authoritative
// in the backend and may change between an offer and its acceptance.
type authorityGroup struct {
	lead      int64
	lifetimes map[int64]uint64
}

func (w *Worker) localAuthority(id int64) (authority, error) {
	if _, ok := w.reg.PublishedSpace(id); !ok {
		return authority{}, ErrAuthority
	}
	if w.partition == nil {
		inc, _ := w.reg.Incarnation(id)
		// Hook-free registry replacement starts new lifetimes for all
		// restored entities, including those keeping their numeric IDs.
		if g := w.groups[id]; g != nil && g.lifetimes[id] != inc {
			w.clearGroup(g)
		}
		return authority{worker: w, generation: inc, lifetime: inc}, nil
	}
	a := w.gateway.authority(id)
	if a.worker != w {
		return authority{}, ErrAuthority
	}
	return a, nil
}

// SetAuthorityGroup sets or replaces a lead's explicit associations on its
// tick. All IDs must be distinct and locally authoritative. Joints still
// bind every connected entity, including those omitted from memberIDs.
// A lead with no explicit members can select a jointed assembly's lead.
func (w *Worker) SetAuthorityGroup(leadID int64, memberIDs ...int64) error {
	if w.transferring {
		return ErrWorkerBusy
	}
	g := &authorityGroup{lead: leadID, lifetimes: make(map[int64]uint64, 1+len(memberIDs))}
	for _, id := range append([]int64{leadID}, memberIDs...) {
		if _, duplicate := g.lifetimes[id]; duplicate {
			return fmt.Errorf("%w: duplicate member %d", ErrAuthorityGroup, id)
		}
		a, err := w.localAuthority(id)
		if err != nil {
			return err
		}
		if prior := w.groups[id]; prior != nil && prior.lead != leadID {
			return fmt.Errorf("%w: entity %d already belongs to lead %d", ErrAuthorityGroup, id, prior.lead)
		}
		g.lifetimes[id] = a.lifetime
	}
	prior := w.groups[leadID]
	if err := w.checkGroupIdle(prior); err != nil {
		return err
	}
	// Validate the proposed links against the live physical graph before
	// replacing any previous associations.
	component, err := w.resolveGroup(leadID, g)
	if err != nil {
		return err
	}
	if len(memberIDs) == 0 && !component.physical {
		return fmt.Errorf("%w: no members", ErrAuthorityGroup)
	}
	for _, m := range component.members {
		if w.outgoing[m.id] != nil {
			return ErrWorkerBusy
		}
	}
	w.clearGroup(prior)
	w.installGroup(g)
	return nil
}

// RemoveAuthorityGroup removes a lead's explicit associations on its tick.
// Connected physical components remain grouped with automatic leads.
func (w *Worker) RemoveAuthorityGroup(leadID int64) error {
	if w.transferring {
		return ErrWorkerBusy
	}
	if _, err := w.localAuthority(leadID); err != nil {
		return err
	}
	g := w.groups[leadID]
	if g == nil || g.lead != leadID {
		return ErrAuthorityGroup
	}
	if err := w.checkGroupIdle(g); err != nil {
		return err
	}
	w.clearGroup(g)
	return nil
}

// AuthorityGroup reports the local effective lead on the Worker tick. A joint
// between existing groups selects the lowest explicit lead until they split.
// Without an explicit lead, the lowest attached entity ID leads the component.
func (w *Worker) AuthorityGroup(entityID int64) (leadID int64, grouped bool) {
	c, err := w.resolveGroup(entityID, nil)
	if err != nil || !c.grouped() {
		return 0, false
	}
	return c.lead, true
}

func (w *Worker) checkGroupIdle(g *authorityGroup) error {
	if g != nil {
		for id := range g.lifetimes {
			if w.outgoing[id] != nil {
				return ErrWorkerBusy
			}
		}
	}
	return nil
}

func (w *Worker) installGroup(g *authorityGroup) {
	if w.groups == nil {
		w.groups = make(map[int64]*authorityGroup)
	}
	for id := range g.lifetimes {
		w.groups[id] = g
	}
}

func (w *Worker) clearGroup(g *authorityGroup) {
	if g != nil {
		for id := range g.lifetimes {
			delete(w.groups, id)
		}
	}
}

func (w *Worker) removeGroupMember(id int64) {
	g := w.groups[id]
	if g == nil {
		return
	}
	if g.lead == id {
		w.clearGroup(g)
		return
	}
	delete(w.groups, id)
	delete(g.lifetimes, id)
	if len(g.lifetimes) == 1 {
		// Losing the last explicit passenger must not replace the game’s
		// chosen lead while a jointed assembly still exists.
		if component, err := w.resolveGroup(g.lead, nil); err == nil && !component.grouped() {
			w.clearGroup(g)
		}
	}
}

// An offer owns only stable identifiers and fences, never a borrowed entity.
type memberIdentity struct {
	id                   int64
	lifetime, generation uint64
}

type authorityComponent struct {
	lead               int64
	members            []memberIdentity
	physical, anchored bool
}

func (c authorityComponent) grouped() bool { return c.physical || c.anchored || len(c.members) > 1 }

// resolveGroup closes explicit links over both physical graphs. Each backend
// returns a complete component, so visit it only once per dimension, even
// when explicit associations include several members of the same assembly.
func (w *Worker) resolveGroup(id int64, replacement *authorityGroup) (authorityComponent, error) {
	var c authorityComponent
	queue := []int64{id}
	seen := make(map[int64]bool)
	var visited [2]map[int64]bool
	var explicit *authorityGroup
	for i := 0; i < len(queue); i++ {
		key := queue[i]
		if seen[key] {
			continue
		}
		seen[key] = true
		a, err := w.localAuthority(key)
		if err != nil {
			return c, err
		}
		c.members = append(c.members, memberIdentity{key, a.lifetime, a.generation})
		g := w.groups[key]
		if replacement != nil {
			if g != nil && g.lead == replacement.lead {
				g = nil
			}
			if _, ok := replacement.lifetimes[key]; ok {
				g = replacement
			}
		}
		if g != nil {
			if g.lifetimes[key] != a.lifetime {
				return c, ErrAuthority
			}
			// A new link must not create competing leads. A later joint can
			// connect two valid groups, which retain their separate links.
			if explicit != nil && explicit != g && replacement != nil {
				return c, fmt.Errorf("%w: conflicting leads %d and %d", ErrAuthorityGroup, explicit.lead, g.lead)
			}
			if explicit == nil || g.lead < explicit.lead {
				explicit = g
			}
			if key == g.lead {
				for member := range g.lifetimes {
					queue = append(queue, member)
				}
			} else if !seen[g.lead] {
				queue = append(queue, g.lead)
			}
		}
		for dim, adapter := range [...]*transferAdapter{&transfer2D, &transfer3D} {
			if adapter.component == nil || visited[dim][key] {
				continue
			}
			links, err := adapter.component(w, key)
			if err != nil {
				return c, err
			}
			c.anchored = c.anchored || links.anchored
			c.physical = c.physical || links.jointed || len(links.ids) > 0
			if len(links.ids) > 0 {
				if visited[dim] == nil {
					visited[dim] = make(map[int64]bool)
				}
				for _, other := range links.ids {
					visited[dim][other] = true
					if !seen[other] {
						queue = append(queue, other)
					}
				}
			}
		}
	}
	slices.SortFunc(c.members, func(a, b memberIdentity) int { return cmp.Compare(a.id, b.id) })
	c.lead = c.members[0].id
	if explicit != nil {
		c.lead = explicit.lead
	}
	return c, nil
}
