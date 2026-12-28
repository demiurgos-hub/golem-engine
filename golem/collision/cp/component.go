package collisioncp

import (
	"errors"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/jakecoffman/cp/v2"
)

func gameplayAnchor(body *cp.Body) cp.Vector {
	p := body.Position()
	// The static end is stationary even when the solver has pivot error.
	body.EachConstraint(func(c *cp.Constraint) {
		if pivot, ok := c.Class.(*cp.PivotJoint); ok && pivot != nil {
			if c.A().GetType() == cp.BODY_STATIC {
				p = c.A().LocalToWorld(pivot.AnchorA)
			} else if c.B().GetType() == cp.BODY_STATIC {
				p = c.B().LocalToWorld(pivot.AnchorB)
			}
		}
	})
	return p
}

// WorkerPose reports the physical pose with a stationary gameplay anchor
// for direct world pivots. Deferred circles retain entity-driven poses.
func (b *CpBackend) WorkerPose(id int64) (collision.Vec2, float64, bool, error) {
	body := b.entries[id].body
	if body == nil {
		return collision.Vec2{}, 0, false, nil
	}
	if !b.space.ContainsBody(body) {
		return collision.Vec2{}, 0, false, errors.New("collisioncp: stale registered body")
	}
	p := gameplayAnchor(body)
	if !finite(p.X, p.Y, body.Angle()) {
		return collision.Vec2{}, 0, false, errors.New("collisioncp: invalid body pose")
	}
	return collision.Vec2(p), body.Angle(), true, nil
}

type assembly struct {
	bodies   []*cp.Body
	joints   []*managedJoint
	anchored bool
}

// Native adjacency also exposes raw constraints added through Space. The
// degree check catches managed constraints removed behind the backend's back.
func (b *CpBackend) assembly(roots []*cp.Body) (assembly, error) {
	var out assembly
	seen := make(map[*cp.Body]bool)
	for _, body := range roots {
		if !seen[body] {
			seen[body] = true
			out.bodies = append(out.bodies, body)
		}
	}
	visited := make(map[*cp.Constraint]bool)
	for i := 0; i < len(out.bodies); i++ {
		body := out.bodies[i]
		if !b.space.ContainsBody(body) {
			return assembly{}, errors.New("collisioncp: stale or foreign assembly body")
		}
		if body.GetType() == cp.BODY_STATIC {
			out.anchored = true
			continue
		}
		var err error
		count := 0
		body.EachConstraint(func(c *cp.Constraint) {
			count++
			if err != nil || visited[c] {
				return
			}
			visited[c] = true
			j := b.byConstraint[c]
			if j == nil || !b.space.ContainsConstraint(c) {
				err = errors.New("collisioncp: unmanaged constraint, use AddJoint")
				return
			}
			if _, _, err = j.snapshot(); err != nil {
				return
			}
			out.joints = append(out.joints, j)
			other := c.A()
			if other == body {
				other = c.B()
			}
			if other.GetType() == cp.BODY_STATIC {
				out.anchored = true
				return
			}
			if !seen[other] {
				seen[other] = true
				out.bodies = append(out.bodies, other)
			}
		})
		if err != nil {
			return assembly{}, err
		}
		if count != b.degree[body] {
			return assembly{}, errors.New("collisioncp: inconsistent managed constraint graph")
		}
	}
	return out, nil
}

// WorkerComponent discovers connected registered bodies via helpers. Shared
// static geometry terminates traversal and permanently anchors this component
// until its last world constraint is detached.
func (b *CpBackend) WorkerComponent(id int64) (collision.Component, error) {
	var out collision.Component
	body := b.entries[id].body
	if body == nil {
		return out, nil
	}
	if b.degree[body] == 0 && body.GetType() != cp.BODY_STATIC {
		var raw bool
		body.EachConstraint(func(*cp.Constraint) { raw = true })
		if raw {
			return out, errors.New("collisioncp: unmanaged constraint, use AddJoint")
		}
		return out, nil
	}
	g, err := b.assembly([]*cp.Body{body})
	if err != nil {
		return out, err
	}
	out.Jointed, out.Anchored = len(g.joints) > 0, g.anchored
	for _, v := range g.bodies {
		id, registered := b.owners[v]
		if !registered && v.UserData == nil {
			continue
		}
		key, ok := v.UserData.(int64)
		if !registered || !ok || key != id || b.entries[key].body != v {
			return collision.Component{}, errors.New("collisioncp: unrecognized assembly body identity")
		}
		out.IDs = append(out.IDs, key)
	}
	slices.Sort(out.IDs)
	return out, nil
}
