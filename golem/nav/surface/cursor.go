package surface

import "context"

// Cursor is a location its owner may have a query overwrite. A follower keeps
// one for its body and lets a CursorQuery place and move it, instead of
// receiving a newly allocated Location from every projection and step. Placed
// is false until a projection succeeded. A placed cursor is a valid Location
// for every method of a query on the view that placed it, and goes stale with
// that view like any other location.
type Cursor interface {
	Location
	Placed() bool
}

// CursorQuery optionally projects and moves in place, without allocating. A
// cursor belongs to the backend whose query created it, and to one owner: the
// query changes it, so it must not be shared between followers or goroutines.
type CursorQuery interface {
	// NewCursor returns an unplaced cursor. It can be placed by this query and
	// by later queries of the same backend, on any view.
	NewCursor() Cursor
	// ProjectTo is Project that places cursor on the projected surface. The
	// cursor is placed only when the status is Complete; otherwise it keeps
	// its place. A hint in the options may be the cursor itself.
	ProjectTo(ctx context.Context, cursor Cursor, position Vec3, options ProjectionOptions, filter Filter) Status
	// MoveTo is Move from the cursor's place that leaves the cursor where the
	// step ended. The cursor moves only when the status is Complete or
	// Partial. A cursor that is unplaced, foreign or of another view returns
	// Stale.
	MoveTo(ctx context.Context, cursor Cursor, target Vec3, filter Filter) Status
}
