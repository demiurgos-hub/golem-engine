// Package agent follows routes across a navigation surface for bodies the game
// moves itself. The game asks an Agent for a route, calls Step each tick with
// the distance the body may travel, and writes the returned position; the agent
// never touches an entity. It is the counterpart of a Unity NavMeshAgent or an
// A* RichAI whose position updates are switched off.
//
// The package reads the mesh through the surface interfaces only, so it works
// on any backend whose queries implement surface.RouteQuery.
package agent

import (
	"context"
	"errors"
	"math"

	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
)

// Progress is what an agent did on one step.
type Progress uint8

const (
	// Idle means the agent has no route and no search waiting.
	Idle Progress = iota
	// Waiting means a search is queued and there is no older route to follow meanwhile.
	Waiting
	// Walking means the agent moved along its route.
	Walking
	// Arrived means the agent reached the end of its route.
	Arrived
	// Failed means the agent found no route, left the mesh or stopped making progress.
	Failed
)

// Mesh is the navigation mesh a group's agents walk on. Query returns the query
// over the current mesh and that mesh's revision, which changes whenever the
// mesh is replaced; ok is false while there is no mesh. The query is the
// group's to use until the next call. A navmesh.World is a Mesh.
type Mesh interface {
	Query() (query surface.RouteQuery, revision uint64, ok bool)
}

// Config tunes every agent of a group. A zero field selects its default.
type Config struct {
	// DestinationSnap is how far, in every direction, a destination may lie
	// from walkable ground and still be accepted. Every destination pays for
	// a lookup of this size, so keep it small. Default 2.
	DestinationSnap float64
	// StartSnap is how far a body may stand from walkable ground and still be
	// found, and how far the far end of a link may lie from the mesh. Default 2.
	StartSnap float64
	// CornerReached is how close an agent must come to a route corner before it
	// steers to the next one. Default 0.01.
	CornerReached float64
	// Displaced is how far a body may stand from its agent's place on the mesh
	// before the agent finds it again, because something else, such as a
	// knockback, moved it. Default 0.05.
	Displaced float64
	// StuckProgress is the share of a step an agent must cover to count as
	// progressing, and StuckTime how many seconds of consecutive short steps it
	// tolerates before it fails. Defaults 0.1 and 0.25.
	StuckProgress, StuckTime float64
	// MaxCornersPerStep bounds the corners one step may pass. Default 8.
	MaxCornersPerStep int
	// Filter restricts and weights the surfaces every search and step may use.
	Filter surface.Filter
	// Refuse, when set, reports a destination no route may end at, such as one
	// under water. It sees the requested point, before snapping.
	Refuse func(destination surface.Vec3) bool
}

// stepTolerance absorbs the rounding of fixed tick steps, so the stuck timer
// ends on the step that reaches StuckTime instead of one step later.
const stepTolerance = 1e-4

func (c Config) withDefaults() (Config, error) {
	defaults := []struct {
		value *float64
		def   float64
	}{{&c.DestinationSnap, 2}, {&c.StartSnap, 2}, {&c.CornerReached, .01}, {&c.Displaced, .05}, {&c.StuckProgress, .1}, {&c.StuckTime, .25}}
	for _, d := range defaults {
		if math.IsNaN(*d.value) || math.IsInf(*d.value, 0) || *d.value < 0 {
			return c, errors.New("nav/agent: settings must be finite and not negative")
		}
		if *d.value == 0 {
			*d.value = d.def
		}
	}
	if c.MaxCornersPerStep < 0 {
		return c, errors.New("nav/agent: settings must be finite and not negative")
	}
	if c.MaxCornersPerStep == 0 {
		c.MaxCornersPerStep = 8
	}
	c.Filter = c.Filter.Clone()
	return c, nil
}

// Group holds the agents of one mesh and their queued route searches. Only the
// mesh's owner, such as the tick, may use a group and its agents.
type Group struct {
	mesh    Mesh
	config  Config
	waiting []*Agent
	// goal is the scratch cursor destinations are projected to on a query
	// that places cursors; a destination's location is never kept.
	goal surface.Cursor
}

// NewGroup returns an empty group on mesh.
func NewGroup(mesh Mesh, config Config) (*Group, error) {
	if mesh == nil {
		return nil, errors.New("nav/agent: nil mesh")
	}
	config, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	return &Group{mesh: mesh, config: config}, nil
}

// NewAgent returns an agent that finds the mesh under its body on first use.
func (g *Group) NewAgent() *Agent { return &Agent{group: g} }

// Queued is how many searches wait for the next Search, counting those of
// agents stopped since they asked.
func (g *Group) Queued() int { return len(g.waiting) }

// Search runs every route search requested since the last call, in request
// order, on the current mesh; without a mesh every queued search fails. Call it
// once per tick before stepping the agents. SetDestination already refused
// goals in other regions, so no search floods the node pool proving one
// unreachable.
func (g *Group) Search() {
	if len(g.waiting) == 0 {
		return
	}
	query, revision, ok := g.mesh.Query()
	for i, a := range g.waiting {
		g.waiting[i] = nil
		if !a.queued {
			continue
		}
		a.queued = false
		if !ok {
			a.fail()
			continue
		}
		a.search(query, revision)
	}
	g.waiting = g.waiting[:0]
}

// Agent follows routes across its group's mesh for one moving body: the route
// corners, arrival, and staying on the mesh while sliding along walls.
type Agent struct {
	group *Group
	// at is the body's place on the mesh; nil until the agent is located. On a
	// query that places cursors it is the agent's own cursor, which every step
	// and projection reuses instead of allocating a location.
	at     surface.Location
	cursor surface.Cursor
	// position is where the body last stood; an agent whose place went stale
	// finds the mesh again from it.
	position    surface.Vec3
	located     bool
	destination surface.Vec3
	path        surface.Route
	// corners are the route's corners. The agent keeps the slice's capacity
	// from route to route, so only path says whether there is a route.
	corners []surface.Corner
	next    int
	// retry asks for one more search from the end of a route cut short by the
	// search's node limit or unloaded tiles.
	retry, retried bool
	queued, failed bool
	// stuck accumulates the duration of consecutive short steps.
	stuck, drifting float64
}

// SetDestination asks for a route from the body's position to destination and
// reports whether the request was accepted. The body must stand on the mesh,
// and the destination must be finite, not refused by the group, have walkable
// ground within DestinationSnap, and lie in a region the body's region can
// reach. The search itself waits for the group's next Search; the agent follows
// its old route meanwhile.
func (a *Agent) SetDestination(from, destination surface.Vec3) bool {
	c := &a.group.config
	if !destination.Finite() || c.Refuse != nil && c.Refuse(destination) {
		return false
	}
	query, _, ok := a.group.mesh.Query()
	if !ok || !a.locate(query, from) {
		return false
	}
	a.position = from
	end, ok := a.group.projectGoal(query, destination)
	if !ok || query.PathPossible(a.at, end).Code == surface.Unreachable {
		return false
	}
	a.destination, a.retried, a.failed = destination, false, false
	a.enqueue()
	return true
}

// Stop drops the route and any waiting search.
func (a *Agent) Stop() {
	a.drifting = 0
	a.path, a.corners, a.next = nil, a.corners[:0], 0
	a.queued, a.retry, a.failed, a.stuck = false, false, false, 0
}

// Step moves the body up to distance along its route from position from during
// a step of dt seconds, arriving within arrive of the route's end, measured
// horizontally. It returns the new position and the horizontal direction
// travelled, which is zero when the body did not move. The caller writes the
// position to its body and passes it back as from on the next step; a different
// from, or a replaced mesh, makes the agent find the body again and repair its
// route.
func (a *Agent) Step(from surface.Vec3, distance, arrive, dt float64) (surface.Vec3, surface.Vec3, Progress) {
	return a.step(from, distance, arrive, dt, nil)
}

// cornerState is shared with the non-mutating steering preview. Only a step
// may traverse a link, consume a corner or complete the route.
func (a *Agent) cornerState(i int, from surface.Vec3, arrive float64) (offset float64, arrived, reached bool) {
	offset = horizontal(a.corners[i].Position, from)
	return offset, i == len(a.corners)-1 && offset <= arrive, offset <= a.group.config.CornerReached
}

// DesiredVelocity returns the preferred horizontal velocity toward the next
// corner without advancing the route. StepWithVelocity still owns relocation,
// links and arrival, including on a tick with no preferred motion.
func (a *Agent) DesiredVelocity(from surface.Vec3, speed, arrive float64) surface.Vec3 {
	if a.path != nil && speed > 0 {
		for i := a.next; i < len(a.corners); i++ {
			c := a.corners[i]
			d, arrived, reached := a.cornerState(i, from, arrive)
			if arrived {
				break
			}
			if reached {
				if c.Link != nil {
					break
				}
				continue
			}
			return surface.Vec3{X: (c.Position.X - from.X) * speed / d, Z: (c.Position.Z - from.Z) * speed / d}
		}
	}
	return surface.Vec3{}
}

// StepWithVelocity constrains a horizontal velocity (units per second) to the
// step budget and surface. Zero velocity yields without abandoning the route.
// After displacement or mesh replacement the repaired route supplies the
// direction for this step, still capped at the requested horizontal speed.
// Supply a fresh velocity for the new corner after reaching a turn.
func (a *Agent) StepWithVelocity(from, velocity surface.Vec3, distance, arrive, dt float64) (surface.Vec3, surface.Vec3, Progress) {
	if !velocity.Finite() || !(dt > 0) || !(distance >= 0) {
		return from, surface.Vec3{}, Failed
	}
	return a.step(from, distance, arrive, dt, &velocity)
}

func (a *Agent) step(from surface.Vec3, distance, arrive, dt float64, velocity *surface.Vec3) (surface.Vec3, surface.Vec3, Progress) {
	c := &a.group.config
	query, revision, ok := a.group.mesh.Query()
	if !ok {
		return from, surface.Vec3{}, Failed
	}
	a.position = from
	if a.located && (a.at.Revision() != revision || separation(a.at.Position(), from) > c.Displaced) {
		a.relocate(query, from)
		if velocity != nil && (velocity.X != 0 || velocity.Z != 0) {
			distance = math.Min(distance, math.Hypot(velocity.X, velocity.Z)*dt)
			velocity = nil
		}
	}
	if a.path == nil {
		switch {
		case a.failed:
			return from, surface.Vec3{}, Failed
		case a.queued:
			return from, surface.Vec3{}, Waiting
		}
		return from, surface.Vec3{}, Idle
	}
	if !a.located && !a.locate(query, from) {
		a.fail()
		return from, surface.Vec3{}, Failed
	}
	var facing surface.Vec3
	remaining := distance
	for range c.MaxCornersPerStep {
		corner := a.corners[a.next]
		offset, arrived, atCorner := a.cornerState(a.next, a.at.Position(), arrive)
		if arrived {
			return a.arrive(facing)
		}
		if atCorner {
			if corner.Link != nil {
				if !a.traverse(query, corner.Link.To) {
					a.fail()
					return a.at.Position(), facing, Failed
				}
			}
			a.next++
			a.drifting = 0
			if a.next == len(a.corners) {
				return a.arrive(facing)
			}
			continue
		}
		if remaining <= 0 {
			break
		}
		travel := math.Min(remaining, offset)
		here := a.at.Position()
		t := travel / offset
		target := surface.Vec3{X: here.X + (corner.Position.X-here.X)*t, Y: here.Y + (corner.Position.Y-here.Y)*t, Z: here.Z + (corner.Position.Z-here.Z)*t}
		if velocity != nil {
			speed := math.Hypot(velocity.X, velocity.Z)
			if speed == 0 {
				a.stuck = 0
				return here, facing, Waiting
			}
			travel = math.Min(travel, speed*dt)
			target.X = here.X + velocity.X/speed*travel
			target.Z = here.Z + velocity.Z/speed*travel
			target.Y = here.Y
			remaining = travel
		}
		if !a.move(query, target) {
			a.fail()
			return here, facing, Failed
		}
		reached := a.at.Position()
		if horizontal(reached, here) < travel*c.StuckProgress {
			a.stuck += dt
			if a.stuck >= c.StuckTime-stepTolerance {
				a.fail()
				return reached, facing, Failed
			}
			break
		}
		a.stuck = 0
		facing = direction(here, reached)
		// A detour may slide past a corner. Repair only after sustained
		// movement without progress, never on a single lateral step.
		if velocity != nil && horizontal(reached, corner.Position) > offset-travel*c.StuckProgress {
			a.drifting += dt
			if a.drifting >= math.Max(.75, c.StuckTime) {
				a.drifting = 0
				a.position = reached
				a.relocate(query, reached)
				if a.failed {
					return reached, facing, Failed
				}
				if a.path == nil {
					return reached, facing, Waiting
				}
				return reached, facing, Walking
			}
		} else {
			a.drifting = 0
		}
		remaining -= travel
	}
	a.position = a.at.Position()
	return a.position, facing, Walking
}

func (a *Agent) enqueue() {
	if !a.queued {
		a.queued = true
		a.group.waiting = append(a.group.waiting, a)
	}
}

// search runs the queued search: a destination a replaced mesh has disconnected
// since SetDestination fails without searching, and a search cut short by its
// node limit follows the partial route towards the destination.
func (a *Agent) search(query surface.RouteQuery, revision uint64) {
	c := &a.group.config
	if (!a.located || a.at.Revision() != revision) && !a.locate(query, a.position) {
		a.fail()
		return
	}
	end, ok := a.group.projectGoal(query, a.destination)
	if !ok || query.PathPossible(a.at, end).Code == surface.Unreachable {
		a.fail()
		return
	}
	result := query.FindPath(context.Background(), a.at, end, c.Filter)
	switch {
	case result.Route == nil:
		a.fail()
	case result.Code == surface.Complete:
		a.follow(result.Route, false)
	case result.Code == surface.Partial && result.Reason != surface.Unreachable:
		a.follow(result.Route, !a.retried)
	default:
		a.fail()
	}
}

func (a *Agent) follow(path surface.Route, retry bool) {
	a.drifting = 0
	a.path, a.corners, a.next, a.retry, a.failed, a.stuck = path, a.cornersOf(path), 0, retry, false, 0
	if len(a.corners) == 0 {
		a.fail()
	}
}

// cornersOf copies a route's corners into the agent's own slice when the route
// can append them, so a new route allocates no corner slice once the agent has
// followed one as long.
func (a *Agent) cornersOf(path surface.Route) []surface.Corner {
	if appender, ok := path.(surface.CornerAppender); ok {
		return appender.AppendCorners(a.corners[:0])
	}
	return path.Corners()
}

// arrive ends the route, or searches once more from a partial route's end
// towards the destination.
func (a *Agent) arrive(facing surface.Vec3) (surface.Vec3, surface.Vec3, Progress) {
	position := a.at.Position()
	a.position = position
	retry := a.retry
	a.path, a.corners, a.next, a.retry = nil, a.corners[:0], 0, false
	if retry {
		a.retried = true
		a.enqueue()
		return position, facing, Waiting
	}
	return position, facing, Arrived
}

func (a *Agent) fail() {
	a.Stop()
	a.failed = true
}

// locate finds the walkable surface under a body, within StartSnap.
func (a *Agent) locate(query surface.RouteQuery, position surface.Vec3) bool {
	at, ok := a.place(query, position)
	a.at, a.located = at, ok
	if !ok {
		a.at = nil
	}
	return ok
}

// place projects a point within StartSnap onto the agent's own cursor when the
// query places cursors, and to a new location otherwise. A failed projection
// leaves the cursor, and so a.at, where it was.
func (a *Agent) place(query surface.RouteQuery, position surface.Vec3) (surface.Location, bool) {
	c := &a.group.config
	cursors, ok := query.(surface.CursorQuery)
	if !ok {
		return project(query, position, c.StartSnap, c.Filter)
	}
	if a.cursor == nil {
		a.cursor = cursors.NewCursor()
	}
	options := surface.ProjectionOptions{Horizontal: c.StartSnap, Up: c.StartSnap, Down: c.StartSnap}
	if cursors.ProjectTo(context.Background(), a.cursor, position, options, c.Filter).Code != surface.Complete {
		return nil, false
	}
	return a.cursor, true
}

// move steps the agent's place towards target and reports whether it stayed on
// the mesh.
func (a *Agent) move(query surface.RouteQuery, target surface.Vec3) bool {
	c := &a.group.config
	if a.cursor != nil && a.at == surface.Location(a.cursor) {
		if cursors, ok := query.(surface.CursorQuery); ok {
			code := cursors.MoveTo(context.Background(), a.cursor, target, c.Filter).Code
			return code == surface.Complete || code == surface.Partial
		}
	}
	moved := query.Move(context.Background(), a.at, target, c.Filter)
	if moved.Code != surface.Complete && moved.Code != surface.Partial || moved.Location == nil {
		return false
	}
	a.at = moved.Location
	return true
}

// relocate finds the body again after the mesh was replaced or something moved
// it, and repairs the route from there; a route the repair cannot keep is
// searched again.
func (a *Agent) relocate(query surface.RouteQuery, position surface.Vec3) {
	if !a.locate(query, position) {
		if a.path != nil {
			a.fail()
		}
		return
	}
	if a.path == nil {
		return
	}
	repaired := query.RepairPath(context.Background(), a.path, a.at, a.group.config.Filter)
	if repaired.Route != nil && (repaired.Code == surface.Complete || repaired.Code == surface.Partial && repaired.Reason != surface.Stale && repaired.Reason != surface.Unreachable) {
		a.path, a.corners, a.next = repaired.Route, a.cornersOf(repaired.Route), 0
		return
	}
	a.path, a.corners, a.next = nil, a.corners[:0], 0
	a.enqueue()
}

// traverse crosses an authored link by standing at its far end.
func (a *Agent) traverse(query surface.RouteQuery, to surface.Vec3) bool {
	at, ok := a.place(query, to)
	if ok {
		a.at = at
	}
	return ok
}

// projectGoal finds the walkable surface a destination snaps to. The location
// is only valid until the group's next projection of a goal.
func (g *Group) projectGoal(query surface.RouteQuery, destination surface.Vec3) (surface.Location, bool) {
	c := &g.config
	cursors, ok := query.(surface.CursorQuery)
	if !ok {
		return project(query, destination, c.DestinationSnap, c.Filter)
	}
	if g.goal == nil {
		g.goal = cursors.NewCursor()
	}
	options := surface.ProjectionOptions{Horizontal: c.DestinationSnap, Up: c.DestinationSnap, Down: c.DestinationSnap}
	if cursors.ProjectTo(context.Background(), g.goal, destination, options, c.Filter).Code != surface.Complete {
		return nil, false
	}
	return g.goal, true
}

func project(query surface.RouteQuery, position surface.Vec3, reach float64, filter surface.Filter) (surface.Location, bool) {
	r := query.Project(context.Background(), position, surface.ProjectionOptions{Horizontal: reach, Up: reach, Down: reach}, filter)
	return r.Location, r.Code == surface.Complete && r.Location != nil
}

func horizontal(a, b surface.Vec3) float64 { return math.Hypot(a.X-b.X, a.Z-b.Z) }

func separation(a, b surface.Vec3) float64 {
	return math.Sqrt((a.X-b.X)*(a.X-b.X) + (a.Y-b.Y)*(a.Y-b.Y) + (a.Z-b.Z)*(a.Z-b.Z))
}

// direction is the horizontal unit vector from a to b.
func direction(a, b surface.Vec3) surface.Vec3 {
	d := horizontal(a, b)
	if d == 0 {
		return surface.Vec3{}
	}
	return surface.Vec3{X: (b.X - a.X) / d, Z: (b.Z - a.Z) / d}
}
