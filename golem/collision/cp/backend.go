package collisioncp

import (
	"math"
	"reflect"
	"unsafe"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	"github.com/demiurgos-hub/golem-engine/golem/collision/internal/querygeom"
	cp "github.com/jakecoffman/cp/v2"
)

// bodyEntry holds a registered entity's cp body, shape, trigger flag, and
// whether the body is dynamic (physics-simulated) or kinematic (game-driven).
type bodyEntry struct {
	body     *cp.Body
	shape    *cp.Shape
	shapeDef collision.Shape
	layer    uint32
	mask     uint32
	x, y     float64
	trigger  bool
	dynamic  bool
	dirty    bool
	gridSlot uint32
}

// CpBackend implements collision.Backend using jakecoffman/cp (Chipmunk2D port).
//
// Entities registered with Add are kinematic: game logic remains authoritative
// over their positions (set via Update each tick). Entities registered with
// AddDynamic are dynamic: cp integrates their velocity, applies collision
// impulses, and writes corrected positions back via ReadBack. Both body types
// can coexist in the same space.
//
// SetVelocity and Space are additional methods available on the concrete
// *CpBackend type only; they are not part of collision.Backend.
type CpBackend struct {
	space   *cp.Space
	entries map[int64]bodyEntry
	// dirtyList holds entity IDs whose shape needs ReindexShape before cp
	// queries or Step. Using a flat list avoids per-update map writes.
	dirtyList []int64
	// spaceActive turns true once cp.Space is actually needed (Space, Step,
	// ReadBack, AddDynamic, SetVelocity). Until then kinematic bodies live only
	// in grid, avoiding Chipmunk BBTree pair-list churn in query-only mode.
	spaceActive  bool
	spaceExposed bool
	hasDynamic   bool
	grid         cpGrid
}

// New creates a CpBackend with a zero-gravity space.
func New() *CpBackend {
	space := cp.NewSpace()
	return &CpBackend{
		space:   space,
		entries: make(map[int64]bodyEntry),
	}
}

// materializeSpace creates Chipmunk bodies and shapes for any kinematic
// entries that were deferred while running in query-only mode.
func (b *CpBackend) materializeSpace() {
	if b.spaceActive {
		return
	}
	b.spaceActive = true
	for id, e := range b.entries {
		if e.body != nil {
			continue
		}
		body := cp.NewKinematicBody()
		body.SetPosition(cp.Vector{X: e.x, Y: e.y})
		body.UserData = id
		cpShape := newCPShape(body, e.shapeDef, e.layer, e.mask, e.trigger)
		if cpShape == nil {
			continue
		}
		b.space.AddBody(body)
		b.space.AddShape(cpShape)
		e.body = body
		e.shape = cpShape
		e.dirty = false
		b.entries[id] = e
	}
}

func newCPShape(body *cp.Body, shape collision.Shape, layer, mask uint32, trigger bool) *cp.Shape {
	var cpShape *cp.Shape
	switch s := shape.(type) {
	case collision.Circle:
		cpShape = cp.NewCircle(body, s.R, cp.Vector{})
	case collision.AABB:
		cpShape = cp.NewBox(body, s.W, s.H, 0)
	default:
		return nil
	}
	// cp uses uint for layer/mask categories; convert from uint32.
	cpShape.SetFilter(cp.NewShapeFilter(cp.NO_GROUP, uint(layer), uint(mask)))
	cpShape.SetSensor(trigger)
	return cpShape
}

// Space returns the underlying cp.Space for callers that need direct access
// (e.g. to set gravity, damping, or add static terrain shapes).
func (b *CpBackend) Space() *cp.Space {
	b.materializeSpace()
	if !b.spaceExposed {
		b.spaceExposed = true
		b.flushDirty()
	}
	return b.space
}

// Add registers a collision shape for the given entity as a kinematic body.
// Game logic drives the entity position each tick via Update; cp reports
// contacts but does not autonomously move kinematic bodies.
// Unrecognised shape types are silently ignored.
func (b *CpBackend) Add(entityID int64, shape collision.Shape, layer, mask uint32, trigger bool) {
	var gridEnt cpGridEntry
	switch s := shape.(type) {
	case collision.Circle:
		gridEnt = cpGridEntry{id: entityID, r: s.R, layer: layer, mask: mask, isCircle: true}
	case collision.AABB:
		gridEnt = cpGridEntry{id: entityID, hw: s.W / 2, hh: s.H / 2, layer: layer, mask: mask}
	default:
		return
	}
	if !b.spaceActive {
		gridSlot := b.grid.insert(gridEnt)
		b.entries[entityID] = bodyEntry{
			shapeDef: shape,
			layer:    layer,
			mask:     mask,
			trigger:  trigger,
			gridSlot: gridSlot,
		}
		return
	}
	body := cp.NewKinematicBody()
	b.registerBody(entityID, body, shape, layer, mask, trigger, false)
}

// AddDynamic registers a collision shape for the given entity as a dynamic
// body. cp integrates the body's velocity, applies collision-response
// impulses when it contacts other solid shapes, and reports the corrected
// position via ReadBack each tick. Update is a no-op for dynamic bodies—cp
// owns their position after registration.
//
// x, y set the initial world-space position. Use the entity's current
// Position() at spawn time.
//
// mass and moment control the body's inertia. Use Chipmunk's helpers for
// sensible values (e.g. cp.MomentForCircle, cp.MomentForBox).
//
// When trigger is true the shape is a sensor: overlaps are detected and
// reported, but cp does not generate collision-response impulses for it.
//
// Unrecognised shape types are silently ignored.
func (b *CpBackend) AddDynamic(entityID int64, shape collision.Shape, layer, mask uint32, trigger bool, mass, moment, x, y float64) {
	switch shape.(type) {
	case collision.Circle, collision.AABB:
	default:
		return
	}
	b.materializeSpace()
	body := cp.NewBody(mass, moment)
	body.SetPosition(cp.Vector{X: x, Y: y})
	b.registerBody(entityID, body, shape, layer, mask, trigger, true)
}

func (b *CpBackend) registerBody(entityID int64, body *cp.Body, shape collision.Shape, layer, mask uint32, trigger, dynamic bool) {
	body.UserData = entityID

	var gridEnt cpGridEntry
	switch s := shape.(type) {
	case collision.Circle:
		gridEnt = cpGridEntry{id: entityID, r: s.R, layer: layer, mask: mask, isCircle: true}
	case collision.AABB:
		gridEnt = cpGridEntry{id: entityID, hw: s.W / 2, hh: s.H / 2, layer: layer, mask: mask}
	default:
		return
	}
	cpShape := newCPShape(body, shape, layer, mask, trigger)
	if cpShape == nil {
		return
	}

	b.space.AddBody(body)
	b.space.AddShape(cpShape)

	pos := body.Position()
	gridEnt.x = pos.X
	gridEnt.y = pos.Y
	var gridSlot uint32
	if dynamic {
		b.hasDynamic = true
	} else {
		gridSlot = b.grid.insert(gridEnt)
	}

	b.entries[entityID] = bodyEntry{
		body:     body,
		shape:    cpShape,
		shapeDef: shape,
		layer:    layer,
		mask:     mask,
		x:        pos.X,
		y:        pos.Y,
		trigger:  trigger,
		dynamic:  dynamic,
		dirty:    true,
		gridSlot: gridSlot,
	}
	b.dirtyList = append(b.dirtyList, entityID)
}

// flushDirty reindexes every dirty shape so BBQuery sees current positions.
// A locked space (a query issued from a Chipmunk callback during Step or
// another query) cannot be reindexed; the shapes stay dirty until a later
// query or the next Step indexes them.
func (b *CpBackend) flushDirty() {
	if len(b.dirtyList) == 0 || spaceLocked(b.space) {
		return
	}
	for _, id := range b.dirtyList {
		e, ok := b.entries[id]
		if !ok || !e.dirty {
			continue
		}
		e.dirty = false
		b.entries[id] = e
		if e.shape.Space() == b.space {
			b.space.ReindexShape(e.shape)
		}
	}
	b.dirtyList = b.dirtyList[:0]
}

// spaceLockedField locates cp.Space's unexported lock counter; the port
// exposes no accessor, and ReindexShape asserts the space is unlocked.
var spaceLockedField, spaceLockedKnown = reflect.TypeOf((*cp.Space)(nil)).Elem().FieldByName("locked")

// spaceLocked reports whether s is inside Step or a query callback.
func spaceLocked(s *cp.Space) bool {
	if !spaceLockedKnown {
		return false
	}
	switch spaceLockedField.Type.Kind() {
	case reflect.Int:
		return *(*int)(unsafe.Add(unsafe.Pointer(s), spaceLockedField.Offset)) != 0
	case reflect.Int32:
		return *(*int32)(unsafe.Add(unsafe.Pointer(s), spaceLockedField.Offset)) != 0
	case reflect.Int64:
		return *(*int64)(unsafe.Add(unsafe.Pointer(s), spaceLockedField.Offset)) != 0
	default:
		return reflect.ValueOf(s).Elem().FieldByIndex(spaceLockedField.Index).Int() != 0
	}
}

// Remove unregisters the entity's body and shape from the space.
func (b *CpBackend) Remove(entityID int64) {
	e, ok := b.entries[entityID]
	if !ok {
		return
	}
	if !e.dynamic {
		b.grid.remove(e.gridSlot)
	}
	if e.shape != nil {
		b.space.RemoveShape(e.shape)
	}
	if e.body != nil {
		b.space.RemoveBody(e.body)
	}
	delete(b.entries, entityID)
}

// Set replaces the shape, layer, mask, and trigger flag for a registered
// entity. The entity's current position is preserved. No-op if entityID is
// not registered.
//
// If the entity was registered as dynamic (via AddDynamic), the new body is
// also dynamic with the same mass, moment, and velocity. If kinematic, the
// new body is kinematic.
//
// Chipmunk shapes cannot be resized in place, so Set removes the existing
// body and shape from the space and creates new ones.
func (b *CpBackend) Set(entityID int64, shape collision.Shape, layer, mask uint32, trigger bool) {
	e, ok := b.entries[entityID]
	if !ok {
		return
	}
	posX, posY := e.x, e.y
	if e.body != nil {
		pos := e.body.Position()
		posX, posY = pos.X, pos.Y
	}
	isDynamic := e.dynamic
	if isDynamic {
		mass := e.body.Mass()
		moment := e.body.Moment()
		vel := e.body.Velocity()
		b.Remove(entityID)
		b.AddDynamic(entityID, shape, layer, mask, trigger, mass, moment, posX, posY)
		b.SetVelocity(entityID, vel.X, vel.Y)
	} else {
		b.Remove(entityID)
		b.Add(entityID, shape, layer, mask, trigger)
		b.Update(entityID, posX, posY)
	}
}

// Update synchronises the entity's world-space position into its cp body.
// For dynamic bodies this is a no-op: cp owns their position after
// registration and overriding it each tick would defeat the physics solver.
// Spatial queries made before the next Step already see the new position.
func (b *CpBackend) Update(entityID int64, x, y float64) {
	e, ok := b.entries[entityID]
	if !ok || e.dynamic {
		return
	}
	e.x = x
	e.y = y
	b.grid.move(e.gridSlot, x, y)
	if e.body != nil {
		e.body.SetPosition(cp.Vector{X: x, Y: y})
		if !e.dirty {
			e.dirty = true
			b.dirtyList = append(b.dirtyList, entityID)
		}
	}
	b.entries[entityID] = e
}

// SetVelocity sets the velocity of a registered entity's cp body. This is the
// primary way to drive dynamic bodies from game code—call it in OnTick before
// the collision step runs. No-op if the entity is not registered.
//
// This method exists on *CpBackend only; it is not part of collision.Backend.
// Keep a concrete *CpBackend reference (the same one passed to
// Server.SetCollisionBackend) to call it.
func (b *CpBackend) SetVelocity(entityID int64, vx, vy float64) {
	b.materializeSpace()
	e, ok := b.entries[entityID]
	if !ok || e.body == nil {
		return
	}
	e.body.SetVelocityVector(cp.Vector{X: vx, Y: vy})
}

// Step advances the cp simulation by dt and collects all contacts for this
// frame. Each colliding pair is reported once with the normal pointing in the
// push-out direction for entity A.
//
// Contact detection uses SpaceShapeQuery so it works for all body type
// combinations (including kinematic-kinematic). space.Step is still called
// so that dynamic bodies receive physics integration and collision response.
//
// Trigger semantics: if either entity in a pair is a trigger (sensor shape),
// the contact is emitted with Depth = 0. For solid pairs, contacts with
// non-positive depth are skipped (shapes merely touching, not penetrating).
func (b *CpBackend) Step(dt float64) []collision.Contact {
	b.materializeSpace()
	// Advance physics; integrates dynamic bodies and resolves collision
	// response. No-op for kinematic bodies. Step reindexes every shape.
	b.space.Step(dt)
	for _, id := range b.dirtyList {
		if e, ok := b.entries[id]; ok && e.dirty {
			e.dirty = false
			b.entries[id] = e
		}
	}
	b.dirtyList = b.dirtyList[:0]

	// Seen set prevents reporting the same pair twice (ShapeQuery visits
	// each pair from both sides).
	seen := make(map[[2]int64]struct{})
	var contacts []collision.Contact

	for aID, aEntry := range b.entries {
		// ShapeQuery finds all shapes in the space overlapping aEntry.shape.
		// It applies ShapeFilter, so layer/mask rules are respected.
		// It does NOT exclude kinematic-kinematic pairs, unlike EachArbiter.
		b.space.ShapeQuery(aEntry.shape, func(found *cp.Shape, points *cp.ContactPointSet) {
			bID, ok := found.Body().UserData.(int64)
			if !ok {
				return
			}

			pair := [2]int64{aID, bID}
			pairRev := [2]int64{bID, aID}
			if _, exists := seen[pair]; exists {
				return
			}
			if _, exists := seen[pairRev]; exists {
				return
			}
			seen[pair] = struct{}{}

			if points.Count == 0 {
				return
			}

			// ShapesCollide(a=aEntry, b=found) sets Normal pointing from
			// aEntry toward found (A → B). Negate to get the push-out
			// direction for A (away from B).
			n := collision.Vec2{X: -points.Normal.X, Y: -points.Normal.Y}

			bEntry := b.entries[bID]
			if aEntry.trigger || bEntry.trigger {
				// Trigger overlap: signal detection without push-out.
				contacts = append(contacts, collision.Contact{
					A: aID, B: bID, Normal: n, Depth: 0,
				})
				return
			}

			// Distance < 0 when shapes are penetrating; depth > 0 = overlap.
			depth := -points.Points[0].Distance
			if depth <= 0 {
				return
			}
			contacts = append(contacts, collision.Contact{
				A: aID, B: bID, Normal: n, Depth: depth,
			})
		})
	}

	return contacts
}

// ReadBack calls fn for each registered entity with its current body position.
// For kinematic bodies this mirrors what was last set by Update. For dynamic
// bodies the position reflects cp's post-step integration and collision
// resolution, which is how physics-corrected positions are written back to
// entities via PositionWriter each tick.
//
// fn is only called for bodies whose UserData is an int64 (i.e., bodies
// managed by this backend). Bodies added directly via Space() with other
// UserData types are silently skipped.
//
// Note: ReadBack only has an effect on entities whose type implements
// PositionWriter (SetPosition(x, y float32)). All generated Synced* types
// implement it; custom entity types must add SetPosition to receive
// physics-corrected positions.
func (b *CpBackend) ReadBack(fn func(entityID int64, x, y float64)) {
	if !b.spaceActive {
		for id, e := range b.entries {
			fn(id, e.x, e.y)
		}
		return
	}
	b.space.EachBody(func(body *cp.Body) {
		id, ok := body.UserData.(int64)
		if !ok {
			return
		}
		p := body.Position()
		fn(id, p.X, p.Y)
	})
}

// OverlapBox returns the IDs of all registered entities whose shapes overlap
// the axis-aligned box centred at (cx, cy) with half-extents (hw, hh).
// Only entities whose layer has at least one bit in layerMask are returned.
// Uses a bounding-box broadphase via space.BBQuery followed by exact
// narrowphase per entity; no persistent shape is registered.
func (b *CpBackend) OverlapBox(cx, cy, hw, hh float64, layerMask uint32) []int64 {
	if !b.spaceExposed && !b.hasDynamic {
		return b.grid.overlapBox(cx, cy, hw, hh, layerMask)
	}
	b.flushDirty()
	bb := cp.NewBBForExtents(cp.Vector{X: cx, Y: cy}, hw, hh)
	filter := cp.NewShapeFilter(cp.NO_GROUP, cp.ALL_CATEGORIES, uint(layerMask))

	var out []int64
	b.space.BBQuery(bb, filter, func(found *cp.Shape, _ any) {
		id, ok := found.Body().UserData.(int64)
		if !ok {
			return
		}
		e, ok := b.entries[id]
		if !ok {
			return
		}
		pos := e.body.Position()
		if querygeom.OverlapBox(cx, cy, hw, hh, pos.X, pos.Y, primitiveForShape(found)) {
			out = append(out, id)
		}
	}, nil)
	return out
}

// OverlapCircle returns the IDs of all registered entities whose shapes overlap
// the circle centred at (cx, cy) with the given radius.
// Only entities whose layer has at least one bit in layerMask are returned.
func (b *CpBackend) OverlapCircle(cx, cy, radius float64, layerMask uint32) []int64 {
	if !b.spaceExposed && !b.hasDynamic {
		return b.grid.overlapCircle(cx, cy, radius, layerMask)
	}
	b.flushDirty()
	bb := cp.NewBBForCircle(cp.Vector{X: cx, Y: cy}, radius)
	filter := cp.NewShapeFilter(cp.NO_GROUP, cp.ALL_CATEGORIES, uint(layerMask))

	var out []int64
	b.space.BBQuery(bb, filter, func(found *cp.Shape, _ any) {
		id, ok := found.Body().UserData.(int64)
		if !ok {
			return
		}
		e, ok := b.entries[id]
		if !ok {
			return
		}
		pos := e.body.Position()
		if querygeom.OverlapCircle(cx, cy, radius, pos.X, pos.Y, primitiveForShape(found)) {
			out = append(out, id)
		}
	}, nil)
	return out
}

// Raycast returns the first registered entity hit by the segment (x1,y1)→(x2,y2).
// Only entities whose layer has at least one bit in layerMask are considered.
func (b *CpBackend) Raycast(x1, y1, x2, y2 float64, layerMask uint32) (collision.RaycastHit, bool) {
	hits := b.castSegment(x1, y1, x2, y2, 0, 0, layerMask, false)
	if len(hits) == 0 {
		return collision.RaycastHit{}, false
	}
	return hits[0], true
}

// RaycastAll returns all registered entities hit by the segment (x1,y1)→(x2,y2),
// sorted by Fraction (closest first).
func (b *CpBackend) RaycastAll(x1, y1, x2, y2 float64, layerMask uint32) []collision.RaycastHit {
	return b.castSegment(x1, y1, x2, y2, 0, 0, layerMask, true)
}

// BoxCast sweeps an AABB with half-extents (hw, hh) from (ox, oy) by (dx, dy)
// and returns the first entity hit.
func (b *CpBackend) BoxCast(ox, oy, hw, hh, dx, dy float64, layerMask uint32) (collision.RaycastHit, bool) {
	hits := b.castSegment(ox, oy, ox+dx, oy+dy, hw, hh, layerMask, false)
	if len(hits) == 0 {
		return collision.RaycastHit{}, false
	}
	return hits[0], true
}

// BoxCastAll returns all entities hit by sweeping an AABB with half-extents
// (hw, hh) from (ox, oy) by (dx, dy), sorted by Fraction.
func (b *CpBackend) BoxCastAll(ox, oy, hw, hh, dx, dy float64, layerMask uint32) []collision.RaycastHit {
	return b.castSegment(ox, oy, ox+dx, oy+dy, hw, hh, layerMask, true)
}

// CircleCast sweeps a circle with the given radius from (ox, oy) by (dx, dy)
// and returns the first entity hit.
func (b *CpBackend) CircleCast(ox, oy, radius, dx, dy float64, layerMask uint32) (collision.RaycastHit, bool) {
	hits := b.castSegment(ox, oy, ox+dx, oy+dy, -radius, 0, layerMask, false)
	if len(hits) == 0 {
		return collision.RaycastHit{}, false
	}
	return hits[0], true
}

// CircleCastAll returns all entities hit by sweeping a circle with the given
// radius from (ox, oy) by (dx, dy), sorted by Fraction.
func (b *CpBackend) CircleCastAll(ox, oy, radius, dx, dy float64, layerMask uint32) []collision.RaycastHit {
	return b.castSegment(ox, oy, ox+dx, oy+dy, -radius, 0, layerMask, true)
}

// castSegment is the shared implementation for all cast methods.
// qhw/qhh encode the query shape:
//   - qhw == 0, qhh == 0  → ray/line segment
//   - qhw > 0, qhh > 0    → box sweep (AABB half-extents)
//   - qhw < 0, qhh == 0   → circle sweep (radius = -qhw)
//
// When collectAll is false the function still collects and sorts before returning the nearest hit.
func (b *CpBackend) castSegment(px, py, qx, qy, qhw, qhh float64, layerMask uint32, collectAll bool) []collision.RaycastHit {
	dx, dy := qx-px, qy-py
	segLen := math.Sqrt(dx*dx + dy*dy)
	if segLen == 0 {
		return nil
	}
	if !b.spaceExposed && !b.hasDynamic {
		return b.grid.castSegment(px, py, qx, qy, qhw, qhh, layerMask, collectAll)
	}
	b.flushDirty()

	// Broadphase: query the bounding box of the entire sweep.
	minX := math.Min(px, qx)
	maxX := math.Max(px, qx)
	minY := math.Min(py, qy)
	maxY := math.Max(py, qy)
	pad := math.Abs(qhw)
	if qhh > 0 {
		pad = math.Max(pad, qhh)
	}
	bb := cp.NewBBForExtents(
		cp.Vector{X: (minX + maxX) / 2, Y: (minY + maxY) / 2},
		(maxX-minX)/2+pad,
		(maxY-minY)/2+pad,
	)
	filter := cp.NewShapeFilter(cp.NO_GROUP, cp.ALL_CATEGORIES, uint(layerMask))

	var hits []collision.RaycastHit

	b.space.BBQuery(bb, filter, func(found *cp.Shape, _ any) {
		id, ok := found.Body().UserData.(int64)
		if !ok {
			return
		}
		e, ok := b.entries[id]
		if !ok {
			return
		}
		pos := e.body.Position()
		ex, ey := pos.X, pos.Y

		t, n, hit := querygeom.CastSegment(px, py, qx, qy, qhw, qhh, ex, ey, primitiveForShape(found))

		if !hit {
			return
		}
		hx, hy := px+t*dx, py+t*dy
		hits = append(hits, collision.RaycastHit{
			EntityID: id,
			Point:    collision.Vec2{X: hx, Y: hy},
			Normal:   n,
			Fraction: t,
		})
	}, nil)

	if len(hits) == 0 {
		return nil
	}
	collision.SortHits(hits)
	if !collectAll && len(hits) > 0 {
		return hits[:1]
	}
	return hits
}

// primitiveForShape preserves Chipmunk's current bounding-box approximation for
// non-circles, including shapes changed directly through Space().
func primitiveForShape(s *cp.Shape) querygeom.Primitive {
	if circle, ok := s.Class.(*cp.Circle); ok {
		return querygeom.Circle(circle.Radius())
	}
	bb := s.BB()
	return querygeom.Box((bb.R-bb.L)/2, (bb.T-bb.B)/2)
}
