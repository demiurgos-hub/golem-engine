package collision

import (
	"errors"
	"math"
)

// WorkerBackend extends Backend for partitioned simulations. Ordinary games
// need only Backend. All calls are tick-owned and made between solver steps.
type WorkerBackend interface {
	Backend
	// WorkerComponent follows constraints through helper bodies, stopping at
	// fixed geometry. A body with no constraints returns the zero component.
	WorkerComponent(id int64) (Component, error)
	// WorkerPose reports the physical gameplay anchor and angle in radians.
	// Return ok=false when the entity itself supplies its pose.
	WorkerPose(id int64) (position Vec2, angle float64, ok bool, err error)
	// ProjectBody captures an immutable, joint-free replica installer. An
	// absent registration returns nil, nil. Projection errors are diagnostic
	// and must not prevent replication of the entity's network state.
	ProjectBody(id int64) (Projection, error)
	// PrepareTransfer stages all registered members and connected helpers.
	// An absent or incompatible destination is allowed only for an empty
	// physical set. A local teleport passes the receiver as destination.
	PrepareTransfer(dst Backend, move Transfer) (TransferStage, error)
}

// TransferSourceFactory is an optional destination capability for entities
// entering a region with schema colliders for the first time. The returned
// empty backend is private to one transfer. Its registrations are staged
// with PrepareTransfer like existing bodies, without handle remapping.
type TransferSourceFactory interface {
	NewTransferSource() WorkerBackend
}

// Component identifies a connected assembly. IDs contains only entity IDs,
// never helper bodies. Anchored components cannot move between Workers.
type Component struct {
	IDs               []int64
	Jointed, Anchored bool
}

// LayerFilter maps a schema collider to its destination's named layer.
type LayerFilter struct {
	Layer, Mask uint32
}

// Projection installs or corrects a replica using only captured values.
// A nil filter preserves the original filter of a directly registered shape.
type Projection func(dst Backend, filter *LayerFilter) error

// TransferMember identifies one group member, with its exact new position.
// ReplaceReplica authorizes excluding an existing destination proxy during
// placement. The caller removes that proxy after validation, before commit.
type TransferMember struct {
	ID             int64
	Position       Vec2
	Filter         *LayerFilter
	ReplaceReplica bool
}

// Transfer is borrowed during PrepareTransfer. Members are in stable order.
// Rotate by Angle radians then add Translation for unattached helpers.
// Ordinary migrations have an identity transform and may retain existing
// solid overlaps. Teleports always use MaxPenetration alone.
type Transfer struct {
	Members               []TransferMember
	Teleport              bool
	Translation           Vec2
	Angle, MaxPenetration float64
	// SameEntity can veto matching an external collider by ID across spaces
	// (for example after ID reuse). Only called during preparation and
	// revalidation. A nil callback assumes IDs are stable.
	SameEntity func(id int64) bool
}

// Validate checks finite coordinates, rotation, tolerance and unique IDs.
func (m Transfer) Validate() error {
	finite := func(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }
	if !finite(m.Translation.X) || !finite(m.Translation.Y) || !finite(m.Angle) ||
		!finite(m.MaxPenetration) || m.MaxPenetration < 0 ||
		!m.Teleport && (m.Translation != (Vec2{}) || m.Angle != 0) {
		return errors.New("collision: invalid transfer transform or tolerance")
	}
	seen := make(map[int64]bool, len(m.Members))
	for _, v := range m.Members {
		if seen[v.ID] || !finite(v.Position.X) || !finite(v.Position.Y) {
			return errors.New("collision: repeated member or invalid landing")
		}
		seen[v.ID] = true
	}
	return nil
}

// TransferStage remains private to the transaction. Validate runs before
// departure. Commit is infallible and must not invoke game code. Rollback
// discards unpublished resources on rejection. After runs after publication
// and may notify the game about replacement handles. All hooks are optional.
type TransferStage struct {
	Validate func() error
	Commit   func()
	Rollback func() error
	After    func()
}

// MigrationBackend exports Worker registrations and overlap evidence on
// the source tick. Observe is called only during export, for every external
// registration whose lifetime must match at installation.
type MigrationBackend interface {
	WorkerBackend
	ExportMigration(members []TransferMember, observe func(int64)) (MigrationImage, Parking, error)
}

// MigrationImage contains independent records. Stage uses only destination
// state and must never dereference a source handle used for remapping.
type MigrationImage interface {
	Stage(dst Backend, move Transfer) (TransferStage, error)
}

// Parking contains source-only operations. Suspend reserves the original
// footprint. Exactly one of Resume and Retire follows a successful suspension.
// A backend with no registrations returns a zero Parking and a nil image.
type Parking struct {
	Suspend func() error
	Resume  func()
	Retire  func()
}
