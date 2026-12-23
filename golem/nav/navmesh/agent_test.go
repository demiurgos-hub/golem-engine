package navmesh

import (
	"context"
	"math"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/nav/agent"
	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
)

// These tests run the stepped agent of golem/nav/agent on a real mesh. They live here because that package's own
// module has no navigation backend.

func agentGroup(t *testing.T, w *World, config agent.Config) *agent.Group {
	t.Helper()
	group, err := agent.NewGroup(w, config)
	if err != nil {
		t.Fatal(err)
	}
	return group
}

// walk steps an agent by step metres per call from position until it stops progressing, and returns where it ended
// and how.
func walk(t *testing.T, a *agent.Agent, position surface.Vec3, step float64) (surface.Vec3, agent.Progress) {
	t.Helper()
	for range 200 {
		next, facing, progress := a.Step(position, step, .3, .05)
		if progress == agent.Walking && facing == (surface.Vec3{}) {
			t.Fatal("a walking step reported no direction")
		}
		if length := math.Hypot(facing.X, facing.Z); facing.Y != 0 || progress == agent.Walking && math.Abs(length-1) > 1e-9 {
			t.Fatalf("direction %+v is not a horizontal unit vector", facing)
		}
		position = next
		if progress != agent.Walking {
			return position, progress
		}
	}
	t.Fatal("the agent never stopped")
	return position, agent.Walking
}

// ledgeWorld hosts the floor at x=-2 and a disconnected walkable ledge 1.5 m above the ground at x=2.
func ledgeWorld(t *testing.T) *World {
	t.Helper()
	w := openWorld(t, Options{})
	placeLedge(t, w)
	return w
}

func placeLedge(t *testing.T, w *World) {
	t.Helper()
	ledge := floorAt("ledge/root/floor", 2)
	ledge[0].Transform[7] = 1.5
	w.Place(ledge)
	tickUntil(t, w, func() bool {
		query, _, _ := w.Query()
		return query.Project(context.Background(), surface.Vec3{X: 2, Y: 1.6}, surface.ProjectionOptions{Horizontal: .3, Up: .5, Down: .5}, surface.Filter{}).Code == surface.Complete
	})
}

func TestAnAgentFollowsItsRouteAndArrivesNearTheDestination(t *testing.T) {
	w := openWorld(t, Options{})
	group := agentGroup(t, w, agent.Config{})
	a := group.NewAgent()
	from, destination := surface.Vec3{X: -3, Z: -3}, surface.Vec3{X: -1, Z: 2.5}
	if !a.SetDestination(from, destination) {
		t.Fatal("a reachable destination was refused")
	}
	if _, _, progress := a.Step(from, .4, .3, .05); progress != agent.Waiting {
		t.Fatalf("before its search ran the agent reported %v, want Waiting", progress)
	}
	group.Search()
	end, progress := walk(t, a, from, .4)
	if progress != agent.Arrived {
		t.Fatalf("the agent ended with %v, want Arrived", progress)
	}
	if d := math.Hypot(end.X-destination.X, end.Z-destination.Z); d > .3 || math.Abs(end.Y) > .2 {
		t.Fatalf("arrived at %+v, %.2f m from the destination", end, d)
	}
	if _, _, progress := a.Step(end, .4, .3, .05); progress != agent.Idle {
		t.Fatalf("an arrived agent reported %v, want Idle", progress)
	}
}

func TestAnAgentRefusesDestinationsItCannotStartTowards(t *testing.T) {
	w := openWorld(t, Options{})
	refused := surface.Vec3{X: -1, Z: -1}
	group := agentGroup(t, w, agent.Config{Refuse: func(destination surface.Vec3) bool { return destination == refused }})
	a := group.NewAgent()
	if a.SetDestination(surface.Vec3{X: -2}, surface.Vec3{X: 30, Z: 30}) {
		t.Fatal("a destination with no walkable ground within reach was accepted")
	}
	if a.SetDestination(surface.Vec3{X: 30, Z: 30}, surface.Vec3{X: -2}) {
		t.Fatal("a body off the navigation mesh was given a route")
	}
	if a.SetDestination(surface.Vec3{X: -2}, refused) {
		t.Fatal("a destination the game refuses was accepted")
	}
	if a.SetDestination(surface.Vec3{X: -2}, surface.Vec3{X: math.NaN()}) {
		t.Fatal("a destination that is not finite was accepted")
	}
	if group.Queued() != 0 {
		t.Fatal("a refused destination queued a route search")
	}
	// A shorter destination snap refuses what the default accepts.
	near := agentGroup(t, w, agent.Config{DestinationSnap: .5}).NewAgent()
	if !a.SetDestination(surface.Vec3{X: -2}, surface.Vec3{X: 1}) || near.SetDestination(surface.Vec3{X: -2}, surface.Vec3{X: 1}) {
		t.Fatal("the destination snap distance was not applied")
	}
}

func TestAnAgentRefusesADisconnectedDestination(t *testing.T) {
	w := ledgeWorld(t)
	group := agentGroup(t, w, agent.Config{})
	if group.NewAgent().SetDestination(surface.Vec3{X: -2}, surface.Vec3{X: 2, Y: 1.5}) {
		t.Fatal("a ledge in another navigation region was accepted")
	}
	if group.Queued() != 0 {
		t.Fatal("a refused destination queued a route search")
	}
}

func TestAQueuedSearchFailsWhenAPublicationDisconnectsItsDestination(t *testing.T) {
	w := openWorld(t, Options{})
	group := agentGroup(t, w, agent.Config{})
	a := group.NewAgent()
	from, destination := surface.Vec3{X: -2, Z: -2}, surface.Vec3{X: .5, Y: 1.5}
	// Until the ledge exists the destination snaps to the floor's edge, which the agent can reach; afterwards it
	// snaps to the ledge above it.
	if !a.SetDestination(from, destination) {
		t.Fatal("a destination snapping to the floor was refused")
	}
	placeLedge(t, w)
	group.Search()
	if _, _, progress := a.Step(from, .4, .3, .05); progress != agent.Failed {
		t.Fatalf("a destination the publication disconnected gave %v, want Failed", progress)
	}
}

func TestSearchRunsEveryQueuedSearchOnce(t *testing.T) {
	w := openWorld(t, Options{})
	group := agentGroup(t, w, agent.Config{})
	first, second, stopped := group.NewAgent(), group.NewAgent(), group.NewAgent()
	from := surface.Vec3{X: -3.5, Z: -3.5}
	first.SetDestination(from, surface.Vec3{X: -.5, Z: 3.5})
	second.SetDestination(from, surface.Vec3{X: -.5, Z: 3})
	second.SetDestination(from, surface.Vec3{X: -.5, Z: 3})
	stopped.SetDestination(from, surface.Vec3{X: -.5, Z: 2.5})
	stopped.Stop()
	if group.Queued() != 3 {
		t.Fatalf("%d searches queued for three requesting agents", group.Queued())
	}
	group.Search()
	for i, a := range []*agent.Agent{first, second} {
		if _, _, progress := a.Step(from, .4, .3, .05); progress != agent.Walking {
			t.Fatalf("queued request %d got %v, want Walking", i, progress)
		}
	}
	if _, _, progress := stopped.Step(from, .4, .3, .05); progress != agent.Idle {
		t.Fatalf("a stopped request got %v, want Idle", progress)
	}
	if group.Queued() != 0 {
		t.Fatalf("%d searches still queued", group.Queued())
	}
}

func TestSteeredFollowerOnMesh(t *testing.T) {
	w := openWorld(t, Options{})
	group := agentGroup(t, w, agent.Config{})
	a := group.NewAgent()
	// The standalone adapter still supports releases predating steering.
	s, ok := any(a).(interface {
		StepWithVelocity(surface.Vec3, surface.Vec3, float64, float64, float64) (surface.Vec3, surface.Vec3, agent.Progress)
		DesiredVelocity(surface.Vec3, float64, float64) surface.Vec3
	})
	if !ok {
		t.Skip("run with the shared navigation workspace")
	}
	p, end := surface.Vec3{X: -3, Z: -3}, surface.Vec3{X: -1, Z: 2.5}
	if !a.SetDestination(p, end) {
		t.Fatal("no route")
	}
	group.Search()
	for range 30 {
		next, _, state := s.StepWithVelocity(p, surface.Vec3{}, .2, .1, .05)
		if state != agent.Waiting || math.Hypot(next.X-p.X, next.Z-p.Z) > 1e-4 {
			t.Fatal(state, next)
		}
		p = next
	}
	p.X += .5
	for i := range 300 {
		v := s.DesiredVelocity(p, 1, .1)
		next, _, state := s.StepWithVelocity(p, v, .2, .1, .05)
		if math.Hypot(next.X-p.X, next.Z-p.Z) > .0501 {
			t.Fatalf("step %d exceeded speed: %v to %v", i, p, next)
		}
		if state == agent.Arrived {
			return
		}
		if state == agent.Waiting {
			group.Search()
		} else if state != agent.Walking {
			t.Fatal(state)
		}
		p = next
	}
	t.Fatal("did not arrive after hold and displacement")
}

func TestAnAgentKeepsGoingAfterAPublicationOrADisplacement(t *testing.T) {
	w := openWorld(t, Options{})
	group := agentGroup(t, w, agent.Config{})
	a := group.NewAgent()
	from, destination := surface.Vec3{X: -3, Z: -3}, surface.Vec3{X: -1, Z: 2.5}
	a.SetDestination(from, destination)
	group.Search()
	position, _, progress := a.Step(from, .4, .3, .05)
	if progress != agent.Walking {
		t.Fatalf("the first step gave %v", progress)
	}
	w.Place(floorAt("live/1/root/floor", 2))
	tickUntil(t, w, func() bool { return walkable(t, w, 2) })
	// A route crossing rebuilt tiles cannot be repaired and is searched again; this fixture is a single tile.
	position, _, progress = a.Step(position, .4, .3, .05)
	if progress == agent.Waiting {
		group.Search()
		position, _, progress = a.Step(position, .4, .3, .05)
	}
	if progress != agent.Walking {
		t.Fatalf("after the publication the agent gave %v, want Walking", progress)
	}
	// Something else moved the body sideways; the agent finds it again and carries on.
	position.X += .5
	end, progress := walk(t, a, position, .4)
	if progress != agent.Arrived || math.Hypot(end.X-destination.X, end.Z-destination.Z) > .3 {
		t.Fatalf("ended with %v at %+v", progress, end)
	}
}

// TestAnAgentKeepsItsRouteAcrossAPublicationElsewhere checks the repair the tick query allows: a publication that
// leaves the route's tiles alone costs the agent no new search.
func TestAnAgentKeepsItsRouteAcrossAPublicationElsewhere(t *testing.T) {
	source := NewSource(floorAssets{})
	source.Add(floorAt(hostedFloor, -2))
	config := DefaultWorldConfig("world-test", surface.Vec3{X: -4, Y: -1, Z: -4}, surface.Vec3{X: 28, Y: 3, Z: 4})
	config.TileSize = 16
	w, err := Open(context.Background(), source, config, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	group := agentGroup(t, w, agent.Config{})
	a := group.NewAgent()
	from, destination := surface.Vec3{X: -3, Z: -3}, surface.Vec3{X: -1, Z: 2.5}
	a.SetDestination(from, destination)
	group.Search()
	position, _, _ := a.Step(from, .4, .3, .05)
	w.Place(floorAt("live/1/root/floor", 24))
	tickUntil(t, w, func() bool { return walkable(t, w, 24) })
	position, _, progress := a.Step(position, .4, .3, .05)
	if progress != agent.Walking || group.Queued() != 0 {
		t.Fatalf("a publication elsewhere gave %v with %d searches queued", progress, group.Queued())
	}
	if end, progress := walk(t, a, position, .4); progress != agent.Arrived || math.Hypot(end.X-destination.X, end.Z-destination.Z) > .3 {
		t.Fatalf("ended with %v at %+v", progress, end)
	}
}
