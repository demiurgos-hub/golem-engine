package agent

import (
	"context"
	"math"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
)

// These tests use a mesh that is one straight corridor along X, on which an agent can be held in place. The tests on
// a real mesh are in golem/nav/navmesh.

type spot struct {
	at       surface.Vec3
	revision uint64
}

func (s spot) Position() surface.Vec3 { return s.at }
func (s spot) Revision() uint64       { return s.revision }

type line []surface.Corner

func (l line) Corners() []surface.Corner     { return append([]surface.Corner(nil), l...) }
func (l line) Tiles() []surface.TileRevision { return nil }

// corridor is a Mesh and its own query. held stops every move, as a wall or another body would.
type corridor struct {
	revision uint64
	missing  bool
	held     bool
	creep    float64
}

func (c *corridor) Query() (surface.RouteQuery, uint64, bool) { return c, c.revision, !c.missing }

func (c *corridor) Project(_ context.Context, p surface.Vec3, _ surface.ProjectionOptions, _ surface.Filter) surface.ProjectionResult {
	return surface.ProjectionResult{Status: surface.Status{Code: surface.Complete, Reason: surface.Complete}, Location: spot{surface.Vec3{X: p.X}, c.revision}}
}

func (c *corridor) FindPath(_ context.Context, _, to surface.Location, _ surface.Filter) surface.PathResult {
	return surface.PathResult{Status: surface.Status{Code: surface.Complete, Reason: surface.Complete}, Route: line{{Position: to.Position()}}}
}

func (c *corridor) Move(_ context.Context, from surface.Location, target surface.Vec3, _ surface.Filter) surface.MoveResult {
	reached := target
	if c.held {
		reached = from.Position()
		reached.X += c.creep
	}
	return surface.MoveResult{Status: surface.Status{Code: surface.Complete, Reason: surface.Complete}, Location: spot{reached, c.revision}}
}

func (c *corridor) Height(context.Context, surface.Location) surface.HeightResult {
	return surface.HeightResult{}
}

func (c *corridor) Raycast(context.Context, surface.Location, surface.Vec3, surface.Filter) surface.RaycastResult {
	return surface.RaycastResult{}
}

func (c *corridor) RepairPath(_ context.Context, route surface.Route, _ surface.Location, _ surface.Filter) surface.PathResult {
	return surface.PathResult{Status: surface.Status{Code: surface.Complete, Reason: surface.Complete}, Route: route}
}

func (c *corridor) PathPossible(_, _ surface.Location) surface.Status {
	return surface.Status{Code: surface.Complete, Reason: surface.Complete}
}

func walking(t *testing.T, mesh *corridor, config Config) (*Group, *Agent) {
	t.Helper()
	group, err := NewGroup(mesh, config)
	if err != nil {
		t.Fatal(err)
	}
	a := group.NewAgent()
	if !a.SetDestination(surface.Vec3{}, surface.Vec3{X: 100}) {
		t.Fatal("the corridor refused a destination")
	}
	group.Search()
	if position, direction, progress := a.Step(surface.Vec3{}, 1, .3, .05); progress != Walking || position.X != 1 || direction != (surface.Vec3{X: 1}) {
		t.Fatalf("the first step gave %v at %+v heading %+v", progress, position, direction)
	}
	return group, a
}

func TestAnAgentGivesUpAfterAQuarterSecondOfShortStepsAtAnyTickRate(t *testing.T) {
	for _, rate := range []int{20, 60} {
		mesh := &corridor{revision: 1}
		_, a := walking(t, mesh, Config{})
		mesh.held = true
		// A game on a float32 tick passes the rounded step, which must not add a tick.
		dt, steps := float64(float32(1)/float32(rate)), rate/4
		position := surface.Vec3{X: 1}
		for step := 1; step <= steps; step++ {
			var progress Progress
			position, _, progress = a.Step(position, 1, .3, dt)
			if gaveUp := progress == Failed; gaveUp != (step == steps) {
				t.Fatalf("%d Hz short step %d gave %v; want to give up on step %d", rate, step, progress, steps)
			}
		}
		if _, _, progress := a.Step(position, 1, .3, dt); progress != Failed {
			t.Fatalf("a failed agent reported %v", progress)
		}
		// A new destination clears the failure.
		mesh.held = false
		if !a.SetDestination(position, surface.Vec3{X: 100}) {
			t.Fatal("a failed agent refused a new destination")
		}
	}
}

func TestProgressBelowAShareOfTheStepCountsAsStuckAndAFullStepResetsIt(t *testing.T) {
	mesh := &corridor{revision: 1}
	_, a := walking(t, mesh, Config{StuckTime: 1})
	mesh.held, mesh.creep = true, .09
	position := surface.Vec3{X: 1}
	for range 3 {
		var progress Progress
		if position, _, progress = a.Step(position, 1, .3, .25); progress != Walking {
			t.Fatalf("a creeping agent reported %v before its stuck time", progress)
		}
	}
	// One step that covers a tenth of its distance starts the count again.
	mesh.creep = .1
	position, _, _ = a.Step(position, 1, .3, .25)
	mesh.creep = 0
	for step := 1; step <= 4; step++ {
		var progress Progress
		position, _, progress = a.Step(position, 1, .3, .25)
		if (progress == Failed) != (step == 4) {
			t.Fatalf("after progressing, short step %d gave %v", step, progress)
		}
	}
}

func TestWithoutAMeshQueuedSearchesFailAndStepsFail(t *testing.T) {
	mesh := &corridor{revision: 1}
	group, err := NewGroup(mesh, Config{})
	if err != nil {
		t.Fatal(err)
	}
	a := group.NewAgent()
	a.SetDestination(surface.Vec3{}, surface.Vec3{X: 5})
	mesh.missing = true
	if _, _, progress := a.Step(surface.Vec3{}, 1, .3, .05); progress != Failed {
		t.Fatalf("a step without a mesh gave %v", progress)
	}
	group.Search()
	mesh.missing = false
	if _, _, progress := a.Step(surface.Vec3{}, 1, .3, .05); progress != Failed || group.Queued() != 0 {
		t.Fatalf("a search without a mesh left %v with %d queued", progress, group.Queued())
	}
	if group.NewAgent().SetDestination(surface.Vec3{}, surface.Vec3{X: 5}) != true {
		t.Fatal("the returned mesh refused a destination")
	}
	mesh.missing = true
	if group.NewAgent().SetDestination(surface.Vec3{}, surface.Vec3{X: 5}) {
		t.Fatal("a destination was accepted without a mesh")
	}
}

func TestAnAgentArrivesWithinTheGivenDistanceAndStopsOnRequest(t *testing.T) {
	mesh := &corridor{revision: 1}
	group, _ := NewGroup(mesh, Config{})
	a := group.NewAgent()
	a.SetDestination(surface.Vec3{}, surface.Vec3{X: 2})
	group.Search()
	position, _, progress := a.Step(surface.Vec3{}, 1.5, .3, .05)
	if progress != Walking || position.X != 1.5 {
		t.Fatalf("stepped to %+v with %v", position, progress)
	}
	// The step that comes within the arrival distance ends the route there.
	if position, _, progress = a.Step(position, .3, .3, .05); progress != Arrived || math.Abs(position.X-1.8) > 1e-9 {
		t.Fatalf("within the arrival distance the agent gave %v at %+v", progress, position)
	}
	a.SetDestination(position, surface.Vec3{X: 50})
	group.Search()
	a.Stop()
	if _, _, progress = a.Step(position, 1, .3, .05); progress != Idle {
		t.Fatalf("a stopped agent reported %v", progress)
	}
}

func TestGroupSettingsDefaultAndRejectNonsense(t *testing.T) {
	group, err := NewGroup(&corridor{}, Config{})
	if err != nil {
		t.Fatal(err)
	}
	want := Config{DestinationSnap: 2, StartSnap: 2, CornerReached: .01, Displaced: .05, StuckProgress: .1, StuckTime: .25, MaxCornersPerStep: 8}
	got := group.config
	got.Filter = surface.Filter{}
	if got.DestinationSnap != want.DestinationSnap || got.StartSnap != want.StartSnap || got.CornerReached != want.CornerReached || got.Displaced != want.Displaced ||
		got.StuckProgress != want.StuckProgress || got.StuckTime != want.StuckTime || got.MaxCornersPerStep != want.MaxCornersPerStep {
		t.Fatalf("defaults %+v", got)
	}
	for _, bad := range []Config{{DestinationSnap: -1}, {StartSnap: math.NaN()}, {StuckTime: math.Inf(1)}, {MaxCornersPerStep: -1}} {
		if _, err := NewGroup(&corridor{}, bad); err == nil {
			t.Fatalf("settings %+v accepted", bad)
		}
	}
	if _, err := NewGroup(nil, Config{}); err == nil {
		t.Fatal("a group without a mesh was created")
	}
}

// appended is a route that copies its corners into the caller's slice, as the navmesh adapter's routes do.
type appended struct{ line }

func (r appended) AppendCorners(dst []surface.Corner) []surface.Corner { return append(dst, r.line...) }

func TestAnAgentReusesItsCornerSliceForTheNextRoute(t *testing.T) {
	group, err := NewGroup(&corridor{revision: 1}, Config{})
	if err != nil {
		t.Fatal(err)
	}
	a := group.NewAgent()
	a.follow(appended{line{{Position: surface.Vec3{X: 1}}, {Position: surface.Vec3{X: 2}}, {Position: surface.Vec3{X: 3}}}}, false)
	a.Stop()
	if _, _, progress := a.Step(surface.Vec3{}, 1, .3, .05); progress != Idle {
		t.Fatalf("a stopped agent reported %v", progress)
	}
	var shorter surface.Route = appended{line{{Position: surface.Vec3{X: 9}}}}
	if n := testing.AllocsPerRun(100, func() { a.follow(shorter, false) }); n != 0 {
		t.Fatalf("following a route no longer than an earlier one allocated %v times", n)
	}
	if len(a.corners) != 1 || a.corners[0].Position.X != 9 {
		t.Fatalf("the agent kept corners of its earlier route: %+v", a.corners)
	}
}

func TestSteeringPreservesSpeedAcrossRepair(t *testing.T) {
	for _, change := range []string{"mesh", "displacement"} {
		t.Run(change, func(t *testing.T) {
			mesh := &corridor{revision: 1}
			g, a := walking(t, mesh, Config{})
			p := surface.Vec3{X: 1}
			for _, speed := range []float64{0, .4, 8} {
				if change == "mesh" {
					mesh.revision++
				} else {
					p.X += .5
				}
				got, _, state := a.StepWithVelocity(p, surface.Vec3{Z: speed}, .1, .3, .05)
				want := Walking
				if speed == 0 {
					want = Waiting
				}
				if state != want || math.Abs(got.X-p.X-min(.1, speed*.05)) > 1e-8 || got.Z != 0 || g.Queued() != 0 {
					t.Fatalf("speed %g: %v from %v to %v, queued %d", speed, state, p, got, g.Queued())
				}
				p = got
			}
		})
	}
}

func TestSteeringKeepsSurfaceAndRoute(t *testing.T) {
	mesh := &corridor{revision: 1}
	g, a := walking(t, mesh, Config{})
	p := surface.Vec3{X: 1}
	if v := a.DesiredVelocity(p, 3, .1); v != (surface.Vec3{X: 3}) {
		t.Fatal(v)
	}
	for range 60 {
		if next, _, s := a.StepWithVelocity(p, surface.Vec3{}, .1, .1, .05); s != Waiting || next != p {
			t.Fatal(s, next)
		}
	}
	p, _, s := a.StepWithVelocity(p, surface.Vec3{Z: 4, Y: 99}, .1, .1, .05)
	if s != Walking || p.Z != .1 || p.X != 1 || p.Y != 0 || g.Queued() != 0 {
		t.Fatal(s, p)
	}
	for range 1100 {
		p, _, s = a.StepWithVelocity(p, a.DesiredVelocity(p, 2, .1), .1, .1, .05)
		if s == Arrived {
			return
		}
		if s != Walking {
			t.Fatal(s)
		}
	}
	t.Fatal("failed to complete route after detour")
}
