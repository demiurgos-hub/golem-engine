package physics3d

// Handle is world-qualified and generational. Zero is never a live handle.
type Handle struct {
	World             uint64
	Index, Generation uint32
}
type BodyHandle Handle
type ColliderHandle Handle
type ShapeHandle Handle
type JointHandle Handle
type ContentID string

type MotionMode uint8

const (
	Static MotionMode = iota
	Kinematic
	DrivenCharacter
	FreeDynamic
	ScriptedAction
	ExternalPose
)

type ShapeKind uint8

const (
	Sphere ShapeKind = iota + 1
	Capsule
	Box
	Convex
	TriangleMesh
	Compound
	HeightField
)

// HeightFieldDesc is a square grid in the shape's local XZ plane. Point (x, z)
// lies at (x*SpacingX, Heights[z*Resolution+x]*HeightStep, z*SpacingZ). Solid
// holds one bit per cell in row-major order; clear bits are holes. Each solid
// cell is split along its (x, z)-(x+1, z+1) diagonal into two upward triangles.
type HeightFieldDesc struct {
	Resolution                     int
	SpacingX, SpacingZ, HeightStep float32
	Heights                        []uint16
	Solid                          []byte
}

// MaxHeightFieldResolution bounds HeightFieldDesc.Resolution.
const MaxHeightFieldResolution = 4097

// CellSolid reports whether the cell whose minimum corner is (x, z) is solid.
func (h *HeightFieldDesc) CellSolid(x, z int) bool {
	cell := z*(h.Resolution-1) + x
	return h.Solid[cell/8]&(1<<uint(cell%8)) != 0
}

// Point returns grid point (x, z) in shape-local space.
func (h *HeightFieldDesc) Point(x, z int) Vec3 {
	return Vec3{X: float32(x) * h.SpacingX, Y: float32(h.Heights[z*h.Resolution+x]) * h.HeightStep, Z: float32(z) * h.SpacingZ}
}

// HeightRange returns the lowest and highest local grid heights.
func (h *HeightFieldDesc) HeightRange() (float32, float32) {
	low, high := h.Heights[0], h.Heights[0]
	for _, value := range h.Heights {
		low, high = min(low, value), max(high, value)
	}
	return float32(low) * h.HeightStep, float32(high) * h.HeightStep
}

// ShapeDesc is portable geometry. Box uses half extents; capsule endpoints are
// sphere centres. Mesh indices describe triangles with counter-clockwise winding.
// Compound children own their local transforms. Implementations copy all slices.
// Scale multiplies top-level convex or mesh vertices per axis before the
// collider pose; zero means unit scale and negative components mirror.
// HeightField shapes are top-level and described by Height.
// HullVertexLimit zero requires a convex hull of every input point; a nonzero
// limit explicitly admits a hull of at most that many vertices, as Unity's
// PhysX cooking builds for convex MeshColliders.
type ShapeDesc struct {
	ID                          ContentID
	Kind                        ShapeKind
	Radius                      float32
	PointA, PointB, HalfExtents Vec3
	Scale                       Vec3 `json:",omitzero"`
	HullVertexLimit             int  `json:",omitzero"`
	Vertices                    []Vec3
	Indices                     []uint32
	Children                    []ShapeChild
	Height                      *HeightFieldDesc `json:",omitempty"`
}

// MinHullVertexLimit and MaxHullVertexLimit bound a nonzero ShapeDesc.HullVertexLimit.
const (
	MinHullVertexLimit = 4
	MaxHullVertexLimit = 256
)

// MinShapeScale is the smallest supported magnitude of a ShapeDesc.Scale component.
const MinShapeScale float32 = 0.01

// Scaled reports whether the shape carries a non-unit Scale.
func (s ShapeDesc) Scaled() bool { return s.Scale != (Vec3{}) && s.Scale != (Vec3{X: 1, Y: 1, Z: 1}) }

// ScaleOrUnit returns Scale, or unit scale when Scale is zero.
func (s ShapeDesc) ScaleOrUnit() Vec3 {
	if s.Scale == (Vec3{}) {
		return Vec3{X: 1, Y: 1, Z: 1}
	}
	return s.Scale
}

// ScaledVertex returns vertex i after Scale.
func (s ShapeDesc) ScaledVertex(i int) Vec3 {
	v := s.Vertices[i]
	if s.Scale == (Vec3{}) {
		return v
	}
	return Vec3{X: v.X * s.Scale.X, Y: v.Y * s.Scale.Y, Z: v.Z * s.Scale.Z}
}

// Unscaled returns an equivalent description with Scale applied to copied
// vertices; mirrored meshes swap winding to keep outward triangle faces.
func (s ShapeDesc) Unscaled() ShapeDesc {
	if !s.Scaled() {
		s.Scale = Vec3{}
		return s
	}
	vertices := make([]Vec3, len(s.Vertices))
	for i := range vertices {
		vertices[i] = s.ScaledVertex(i)
	}
	if s.Scale.X*s.Scale.Y*s.Scale.Z < 0 && len(s.Indices) > 0 {
		indices := append([]uint32(nil), s.Indices...)
		for i := 0; i+2 < len(indices); i += 3 {
			indices[i+1], indices[i+2] = indices[i+2], indices[i+1]
		}
		s.Indices = indices
	}
	s.Vertices, s.Scale = vertices, Vec3{}
	return s
}

type ShapeChild struct {
	ID    ContentID
	Pose  Pose
	Shape ShapeDesc
}
type Material struct {
	FrictionCombine, RestitutionCombine      CombineMode
	Friction, Restitution, RollingResistance float32
	ID                                       uint64
}
type CombineMode uint8

const (
	DefaultCombine CombineMode = iota
	Average
	Minimum
	Multiply
	Maximum
)

type Roles struct{ Solid, Sensor, Query bool }
type CollisionFilter struct {
	Category, Mask uint64
	Group          int32
}
type MotionLocks struct{ LinearX, LinearY, LinearZ, AngularX, AngularY, AngularZ bool }
type BodyDesc struct {
	Controller                                        CharacterControllerConfig
	ID                                                ContentID
	Owner                                             int64
	Mode                                              MotionMode
	Pose                                              Pose
	Anchor                                            Pose // body-local transform to gameplay/navigation anchor, not centre of mass
	LinearVelocity, AngularVelocity                   Vec3
	Mass, GravityScale, LinearDamping, AngularDamping float32
	Enabled, Awake, AllowSleep                        bool
	// Continuous selects the backend's per-body bullet policy. In Box3D it adds
	// built-in sweeps against non-bullet dynamic/kinematic targets; it does not
	// toggle world CCD or replace the targeted moving-pair coverage.
	Continuous bool
	Locks      MotionLocks
	// Manual mass properties are body-local. InertiaTensor contains principal
	// moments about CenterOfMass, rotated into the body frame by InertiaRotation.
	ManualCenterOfMass, ManualInertia bool
	CenterOfMass, InertiaTensor       Vec3
	InertiaRotation                   Quat
}
type ColliderDesc struct {
	ID        ContentID
	Owner     int64
	Body      BodyHandle
	Shape     ShapeHandle
	LocalPose Pose
	Enabled   bool
	Roles     Roles
	Filter    CollisionFilter
	Material  Material
	Density   float32
	// Unlisted keeps a sensor out of the backend's spatial index. It still
	// reports the colliders it overlaps, but no query returns it and no other
	// sensor reports it. It requires the Sensor role alone. Use it for large
	// detection volumes on moving bodies, which otherwise slow every search and
	// every pose change around them.
	Unlisted bool `json:",omitzero"`
}
type BodyState struct {
	Support                                       CharacterSupport
	Handle                                        BodyHandle
	ID                                            ContentID
	Owner                                         int64
	Mode                                          MotionMode
	Pose, Anchor                                  Pose
	LinearVelocity, AngularVelocity, CenterOfMass Vec3
	Mass                                          float32
	Enabled, Awake                                bool
}
type Config struct {
	Gravity    Vec3
	Substeps   int
	TickRate   int
	AllowSleep bool
	// Continuous enables world CCD. The Box3D adapter combines native static sweeps
	// with targeted predictive contacts for fast moving pairs, and admits bounded
	// pose trajectories/continuous moving-mesh and sensor handling only in this mode.
	Continuous bool
	Workers    uint32
	// Solver iterations refine native constraints without advancing physical time.
	SolverVelocityIterations, SolverRelaxIterations int
	// PoseMargin is extra slack, in metres, around a non-static body's colliders
	// in the spatial index after SetPose moves them. Zero keeps the backend's
	// margin for simulated motion. A world whose bodies the game places every
	// tick should allow a few ticks of travel, so that most pose changes leave
	// the index untouched.
	PoseMargin float32 `json:",omitzero"`
}

// DefaultConfig returns 20 Hz with four native solver steps and native constraint
// iteration counts. Retained gameplay trajectory boundaries may add intervals.
func DefaultConfig() Config {
	return Config{Gravity: Vec3{Y: -9.81}, Substeps: 4, TickRate: 20, AllowSleep: true, Continuous: true, Workers: 1, SolverVelocityIterations: 1, SolverRelaxIterations: 1}
}

// DefaultBody returns a live body description with explicit identity transforms.
func DefaultBody(mode MotionMode) BodyDesc {
	return BodyDesc{Mode: mode, Pose: Identity(), Anchor: Identity(), Mass: 1, GravityScale: 1, Enabled: true, Awake: true, AllowSleep: true}
}

// DefaultCollider returns a solid/query collider on all collision masks.
func DefaultCollider(body BodyHandle, shape ShapeHandle) ColliderDesc {
	return ColliderDesc{Body: body, Shape: shape, LocalPose: Identity(), Enabled: true, Roles: Roles{Solid: true, Query: true}, Filter: CollisionFilter{Category: 1, Mask: ^uint64(0)}, Material: Material{Friction: 0.5}, Density: 1}
}

type JointKind uint8

const (
	Weld JointKind = iota + 1
	Distance
	Hinge
	Slider
	Spherical
	Motor
	Upright
	Wheel
)

// JointDesc uses body-origin local frames. Hinge rotates about local Z, slider
// translates along local X, wheel suspends along A.X and spins about B.Z.
type JointDesc struct {
	ID                                                               ContentID
	Kind                                                             JointKind
	A, B                                                             BodyHandle
	FrameA, FrameB                                                   Pose
	CollideConnected                                                 bool
	Length, Target, Lower, Upper                                     float32
	Spring, Limit, Drive                                             bool
	Hertz, Damping, MaxForce, MaxTorque, Speed                       float32
	LinearVelocity, AngularVelocity                                  Vec3
	ConeLimit, TwistLimit                                            bool
	ConeAngle, LowerTwist, UpperTwist                                float32
	TargetRotation                                                   Quat
	Steering                                                         bool
	SteeringAngle, SteeringHertz, SteeringDamping, MaxSteeringTorque float32
}
type JointState struct {
	Handle        JointHandle
	ID            ContentID
	Force, Torque Vec3
}

// World is tick-owned. Simulate freezes mutations; Accept publishes the complete
// pending result. Reject faults the world without publishing a partial frame.
// Synchronize is the explicit visibility boundary after direct pose changes.
type World interface {
	CreateShape(ShapeDesc) (ShapeHandle, error)
	DestroyShape(ShapeHandle) error
	CreateBody(BodyDesc) (BodyHandle, error)
	DestroyBody(BodyHandle, CleanupReason) error
	CreateCollider(ColliderDesc) (ColliderHandle, error)
	DestroyCollider(ColliderHandle, CleanupReason) error
	CreateJoint(JointDesc) (JointHandle, error)
	DestroyJoint(JointHandle) error
	Body(BodyHandle) (BodyState, error)
	SetPose(BodyHandle, Pose) error
	SetVelocity(BodyHandle, Vec3, Vec3) error
	SetEnabled(BodyHandle, bool) error
	ApplyForce(BodyHandle, Vec3, Vec3) error
	ApplyTorque(BodyHandle, Vec3) error
	ApplyImpulse(BodyHandle, Vec3, Vec3) error
	Synchronize() error
	Query(Query, []Hit) (QueryResult, error)
	ClosestPoint(ColliderHandle, Vec3) (Hit, error)
	Penetration(ColliderHandle, ColliderHandle) (PenetrationResult, error)
	Simulate(Frame) (FrameResult, error)
	Accept(uint64) error
	Reject(uint64, error) error
	Metrics() Metrics
	Close() error
}

// ScaledShapeWorld is an optional World capability that shares one shape's
// backend geometry with a new shape that differs only by ID and Scale.
type ScaledShapeWorld interface {
	CreateScaledShape(source ShapeHandle, id ContentID, scale Vec3) (ShapeHandle, error)
}

// ColliderEditor is an optional World capability that edits a live collider in
// place. The collider keeps its handle, owner, filter and accepted contact
// pairs, so the next frame reports only the visitors its new geometry gained
// or lost. Both calls obey the same tick ownership and pending-frame mutation
// rules as World and need Synchronize before queries.
type ColliderEditor interface {
	// SetColliderShape replaces the collider's geometry and local pose without
	// emitting contact events. Backends may restrict it to simple convex shapes
	// of the kind the collider already has and report ErrUnsupported otherwise.
	SetColliderShape(ColliderHandle, ShapeHandle, Pose) error
	// SetColliderEnabled turns one collider of a body off or on. Turning it off
	// ends its contact pairs with zero-force Exit events of reason Disabled;
	// turning it on reports every current overlap as Enter in the next frame.
	SetColliderEnabled(ColliderHandle, bool) error
}

// SensorWorld is an optional World capability for worlds whose bodies the game
// places itself and never simulates. EvaluateSensors publishes pending direct
// mutations like Synchronize, then evaluates every sensor once at the current
// poses without integrating time. It returns the cleanup exits queued by
// disabled, deleted or replaced colliders, then the sensor contacts that ended
// (Exit with reason Separated) and those that began (Enter) since the previous
// evaluation, each group in the backend's stable evaluation order. Stay is
// never reported, so the cost follows the contacts that change. Frame counts
// evaluations. A world serves one cadence: Simulate reports ErrUnsupported
// after the first evaluation, and EvaluateSensors after the first frame.
type SensorWorld interface {
	EvaluateSensors() ([]ContactEvent, error)
}

// PreparedShape is backend geometry produced by a ShapePreparer outside a world.
// It is immutable and may be registered in several worlds of that backend.
type PreparedShape interface{ PreparedShapeID() ContentID }

// ShapePreparer cooks shape descriptions without a world. It must be safe for
// concurrent use so callers can prepare independent shapes in parallel.
type ShapePreparer interface {
	PrepareShape(ShapeDesc) (PreparedShape, error)
}

// PreparedShapeWorld is an optional World capability that registers shapes
// produced by its backend's ShapePreparer without cooking them again.
type PreparedShapeWorld interface {
	ShapePreparer() ShapePreparer
	CreatePreparedShape(PreparedShape) (ShapeHandle, error)
}
type Motion struct {
	Body          BodyHandle
	Velocity      Vec3
	SurfaceNormal Vec3
	MaxDriveForce float32
	Segments      []MotionSegment
	PoseSegments  []PoseMotionSegment
	Frozen        bool // captured quarantine: immovable constraint; momentum is discarded
	// Validate is a captured, immutable safety predicate for every swept segment.
	// It must not mutate the world or call gameplay callbacks.
	Validate func(from, to Vec3) bool
	// ValidateBounds additionally protects curved anchor paths between retained
	// rotation samples. It has the same immutable, callback-free requirements.
	ValidateBounds func(min, max Vec3) bool
}

// MotionSegment is retained intent, not an independent physics time step.
// Projection requests a zero-time, clearance-validated initial alignment.
type MotionSegment struct {
	From, Target, SurfaceNormal Vec3
	Delta                       float32
	Projection                  bool
}

// PoseMotionSegment is a timed body-origin trajectory, including shortest-arc
// rotation. It cannot be mixed with navigation MotionSegments in one Motion.
type PoseMotionSegment struct {
	From, Target Pose
	Delta        float32
}

// PoseMotionWorld identifies backends that admit complete rotating trajectories.
// A backend without this capability must not silently consume positions alone.
type PoseMotionWorld interface {
	SupportsPoseMotion() bool
	ValidatePoseMotion(BodyHandle, []PoseMotionSegment) error
}
type Frame struct {
	ID      uint64
	Delta   float32
	Motions []Motion
}
type FrameResult struct {
	ID, Revision uint64
	Bodies       []BodyState
	Events       []ContactEvent
	Substeps     int
	// Microsteps counts actual native solver calls. The retained global-guard
	// counters remain zero with native stepping.
	Microsteps, MotionPairTests, MotionPathRefinements int
	// Targeted native CCD counts sum each attempted step, including steps later
	// rejected by safety validation: unique overlapping swept moving-pair candidates,
	// native TOI calls after policy filters, and predictive solver manifolds
	// (not gameplay events). Built-in post-solve sweep work is separate.
	CCDCandidatePairs, CCDPairTests, CCDPredictiveContacts int
	// TOI continuation counters sum attempted local-impact work once per native
	// step, including failed frames. IslandBodies counts collected participants
	// per impact; ContactRows counts prepared rows across local solves. Neither
	// is a unique count or peak. Events counts impacts, not gameplay callbacks.
	TOIContinuationCandidates, TOIContinuationPairTests, TOIContinuationEvents int
	TOIContinuationIslandBodies, TOIContinuationContactRows                    int
	Intervals                                                                  int // shared subdivisions; their durations still sum to Elapsed
	Elapsed                                                                    float32
	Paths                                                                      []BodyPath
	RejectedMotions                                                            []MotionRejection
}

// MotionRejection records an intent denied before the interacting frame solved.
type MotionRejection struct {
	Body   BodyHandle
	Reason string
}

// BodyPath records every simulated anchor pose, including the frame's start.
type BodyPath struct {
	Body      BodyHandle
	Positions []Vec3
	// Poses are body-origin transforms; Positions remain gameplay anchors.
	// Fractions records their time within the accepted frame, including zero.
	Poses     []Pose
	Fractions []float32
}
type Metrics struct {
	Revision, AcceptedFrames, RejectedFrames           uint64
	Bodies, Colliders, Shapes, Joints, Awake, Substeps int
	SimulatedSeconds                                   float64
	Queries, Overflows                                 uint64
	Fault                                              error
}

// OwnerBinder optionally assigns an entity owner to a body before server
// attachment. Zero-owner colliders inherit the body owner in queries and events;
// colliders with their own nonzero owner keep it. The operation is atomic and
// obeys the same tick ownership and pending-frame mutation rules as World.
type OwnerBinder interface {
	SetOwner(BodyHandle, int64) error
}
