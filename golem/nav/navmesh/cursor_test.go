package navmesh

import (
	"context"
	"math"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
)

type foreignCursor struct{}

func (foreignCursor) Position() surface.Vec3 { return surface.Vec3{} }
func (foreignCursor) Revision() uint64       { return 0 }
func (foreignCursor) Placed() bool           { return true }

func TestCursorsArePlacedAndMovedInPlace(t *testing.T) {
	w := openWorld(t, Options{})
	query, _, _ := w.Query()
	cursors, ok := query.(surface.CursorQuery)
	if !ok {
		t.Fatal("the world's query does not place cursors")
	}
	ctx := context.Background()
	near := surface.ProjectionOptions{Horizontal: .3, Up: .5, Down: .5}
	c := cursors.NewCursor()
	if c.Placed() {
		t.Fatal("a new cursor is placed")
	}
	if cursors.MoveTo(ctx, c, surface.Vec3{X: -1}, surface.Filter{}).Code != surface.Stale {
		t.Fatal("an unplaced cursor moved")
	}
	if cursors.ProjectTo(ctx, c, surface.Vec3{X: 2, Y: .1}, near, surface.Filter{}).Code == surface.Complete || c.Placed() {
		t.Fatal("a cursor was placed off the mesh")
	}
	if st := cursors.ProjectTo(ctx, c, surface.Vec3{X: -2, Y: .1}, near, surface.Filter{}); st.Code != surface.Complete || !c.Placed() || c.Revision() != w.Revision() {
		t.Fatalf("placing a cursor on the floor gave %+v", st)
	}
	if at := c.Position(); math.Abs(at.X+2) > .01 || math.Abs(at.Z) > .01 {
		t.Fatalf("the cursor was placed at %+v", at)
	}

	// A move in place ends where an ordinary move from the same location ends.
	location, _ := worldLocation(t, w, -2)
	target := surface.Vec3{X: -1.2, Z: .7}
	moved := query.Move(ctx, location, target, surface.Filter{})
	if st := cursors.MoveTo(ctx, c, target, surface.Filter{}); st.Code != moved.Code || c.Position() != moved.Location.Position() {
		t.Fatalf("a move in place ended at %+v with %+v; an ordinary move at %+v with %+v", c.Position(), st, moved.Location.Position(), moved.Status)
	}
	// A failed projection leaves the cursor where it was, and it stays a location of its query.
	before := c.Position()
	if cursors.ProjectTo(ctx, c, surface.Vec3{X: 3, Y: .1}, near, surface.Filter{}).Code == surface.Complete || c.Position() != before {
		t.Fatal("a failed projection moved the cursor")
	}
	if query.PathPossible(c, location).Code != surface.Complete {
		t.Fatal("a placed cursor was refused as a location")
	}
	if path := query.FindPath(ctx, c, location, surface.Filter{}); path.Code != surface.Complete {
		t.Fatalf("no route from a cursor: %+v", path.Status)
	}
	if hinted := query.Project(ctx, surface.Vec3{X: -1.5, Y: .1}, surface.ProjectionOptions{Horizontal: .3, Up: .5, Down: .5, Hint: c}, surface.Filter{}); hinted.Code != surface.Complete {
		t.Fatalf("a cursor was refused as a projection hint: %+v", hinted.Status)
	}
	back := surface.Vec3{X: -2}
	if allocations := testing.AllocsPerRun(50, func() {
		cursors.MoveTo(ctx, c, target, surface.Filter{})
		cursors.ProjectTo(ctx, c, back, near, surface.Filter{})
	}); allocations != 0 {
		t.Fatalf("moving and placing a cursor allocated %v times", allocations)
	}

	if cursors.ProjectTo(ctx, foreignCursor{}, back, near, surface.Filter{}).Code != surface.InvalidInput ||
		cursors.MoveTo(ctx, foreignCursor{}, back, surface.Filter{}).Code != surface.Stale {
		t.Fatal("another backend's cursor was accepted")
	}

	// A publication leaves the cursor on the replaced view until the new query places it again.
	w.Place(floorAt("live/1/root/floor", 2))
	tickUntil(t, w, func() bool { return w.Revision() == 2 })
	query, _, _ = w.Query()
	cursors = query.(surface.CursorQuery)
	if cursors.MoveTo(ctx, c, target, surface.Filter{}).Code != surface.Stale || query.PathPossible(c, c).Code != surface.Stale {
		t.Fatal("a cursor of a replaced view was accepted")
	}
	if cursors.ProjectTo(ctx, c, back, near, surface.Filter{}).Code != surface.Complete || c.Revision() != 2 {
		t.Fatal("the new query did not place the cursor again")
	}
	if cursors.MoveTo(ctx, c, surface.Vec3{X: 2}, surface.Filter{}).Code != surface.Complete || math.Abs(c.Position().X-2) > .01 {
		t.Fatalf("the cursor did not cross onto the placed floor: %+v", c.Position())
	}
}
