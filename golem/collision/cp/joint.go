package collisioncp

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync/atomic"

	cp "github.com/jakecoffman/cp/v2"
)

// JointID is a process-local managed joint identity. It survives Worker
// transfers. Native handles are valid only on the owning backend's tick.
type JointID uint64

var nextJoint atomic.Uint64

// JointKind selects a standard Chipmunk constraint.
type JointKind uint8

const (
	Pivot JointKind = iota + 1
	Pin
	Slide
	Groove
	Gear
	Ratchet
	RotaryLimit
	Motor
	DampedSpring
	DampedRotarySpring
)

// JointDesc describes one joint without body handles. Anchors are body-local,
// angles are radians. A zero Pin distance selects the initial separation.
// A groove uses GrooveA and GrooveB on the first body and AnchorB on the second.
// Gear and Ratchet use Phase and respectively Ratio or RatchetStep.
// Limits are distances for Slide, angles for RotaryLimit. Rest is a length
// or angle for the two springs. Motor Rate is in radians per second.
// Set OverrideLimits to specify all three solver limits, including zero.
// GameplayPivot makes ReadBack and WorkerPose report the stationary end of
// a world pivot (for example a door hinge) instead of the body position.
type JointDesc struct {
	Kind                             JointKind
	GameplayPivot                    bool
	AnchorA, AnchorB                 cp.Vector
	GrooveA, GrooveB                 cp.Vector
	Distance, Min, Max               float64
	Phase, Ratio, RatchetStep, Rate  float64
	Rest, Stiffness, Damping         float64
	DisableCollision, OverrideLimits bool
	MaxForce, MaxBias, ErrorBias     float64
}

// Body resolves the current native handle for a registered entity.
func (b *CpBackend) Body(id int64) *cp.Body {
	if b.entries[id].circle != nil {
		b.materializeSpace()
	}
	return b.entries[id].body
}

// AddHelper adds an unregistered dynamic body for a jointed assembly. Shapes
// can be attached through Space. Keep helper and shape UserData nil.
func (b *CpBackend) AddHelper(mass, moment float64) *cp.Body {
	return b.Space().AddBody(construct(func() *cp.Body { return cp.NewBody(mass, moment) }))
}

// AddKinematicHelper adds an unregistered game-driven joint endpoint.
func (b *CpBackend) AddKinematicHelper() *cp.Body {
	return b.Space().AddBody(construct(cp.NewKinematicBody))
}

type managedJoint struct {
	id     JointID
	native *cp.Constraint
	class  cp.Constrainer
	desc   JointDesc
}

func finite(xs ...float64) bool {
	for _, x := range xs {
		if math.IsInf(x, 0) || math.IsNaN(x) {
			return false
		}
	}
	return true
}

func (d JointDesc) valid() bool {
	if !finite(d.AnchorA.X, d.AnchorA.Y, d.AnchorB.X, d.AnchorB.Y, d.GrooveA.X, d.GrooveA.Y, d.GrooveB.X, d.GrooveB.Y, d.Distance, d.Min, d.Max, d.Phase, d.Ratio, d.RatchetStep, d.Rate, d.Rest, d.Stiffness, d.Damping) ||
		d.OverrideLimits && (!finite(d.ErrorBias) || d.ErrorBias < 0 || !(d.MaxForce >= 0) || !(d.MaxBias >= 0)) {
		return false
	}
	switch d.Kind {
	case Pivot, Motor:
		return true
	case Pin:
		return d.Distance >= 0
	case Slide:
		return d.Min >= 0 && d.Max >= d.Min
	case RotaryLimit:
		return d.Max >= d.Min
	case Groove:
		return d.GrooveA != d.GrooveB
	case Gear:
		return d.Ratio != 0 && finite(1/d.Ratio)
	case Ratchet:
		return d.RatchetStep != 0
	case DampedSpring, DampedRotarySpring:
		return d.Stiffness >= 0 && d.Damping >= 0 && (d.Kind == DampedRotarySpring || d.Rest >= 0)
	}
	return false
}

func (d JointDesc) build(a, b *cp.Body) *cp.Constraint {
	var c *cp.Constraint
	switch d.Kind {
	case Pivot:
		c = cp.NewPivotJoint2(a, b, d.AnchorA, d.AnchorB)
	case Pin:
		c = cp.NewPinJoint(a, b, d.AnchorA, d.AnchorB)
		if d.Distance != 0 {
			c.Class.(*cp.PinJoint).Dist = d.Distance
		}
	case Slide:
		c = cp.NewSlideJoint(a, b, d.AnchorA, d.AnchorB, d.Min, d.Max)
	case Groove:
		c = cp.NewGrooveJoint(a, b, d.GrooveA, d.GrooveB, d.AnchorB)
	case Gear:
		c = cp.NewGearJoint(a, b, d.Phase, d.Ratio)
	case Ratchet:
		c = cp.NewRatchetJoint(a, b, d.Phase, d.RatchetStep)
	case RotaryLimit:
		c = cp.NewRotaryLimitJoint(a, b, d.Min, d.Max)
	case Motor:
		c = cp.NewSimpleMotor(a, b, d.Rate)
	case DampedSpring:
		c = cp.NewDampedSpring(a, b, d.AnchorA, d.AnchorB, d.Rest, d.Stiffness, d.Damping)
	case DampedRotarySpring:
		c = cp.NewDampedRotarySpring(a, b, d.Rest, d.Stiffness, d.Damping)
	}
	if d.OverrideLimits {
		c.SetMaxForce(d.MaxForce)
		c.SetMaxBias(d.MaxBias)
		c.SetErrorBias(d.ErrorBias)
	}
	if d.DisableCollision {
		c.SetCollideBodies(false)
	}
	return c
}

// AddJoint creates a managed constraint against two local bodies, including
// helpers or Space().StaticBody. At least one endpoint must be dynamic.
// A dynamic body can have at most one GameplayPivot, attached to a static body.
func (b *CpBackend) AddJoint(a, z *cp.Body, d JointDesc) (JointID, error) {
	if spaceLocked(b.space) || a == nil || z == nil || a == z || !b.space.ContainsBody(a) || !b.space.ContainsBody(z) ||
		a.GetType() != cp.BODY_DYNAMIC && z.GetType() != cp.BODY_DYNAMIC || !d.valid() {
		return 0, errors.New("collisioncp: invalid joint, endpoints or locked space")
	}
	if d.GameplayPivot {
		if d.Kind != Pivot || a.GetType() != cp.BODY_STATIC && z.GetType() != cp.BODY_STATIC {
			return 0, errors.New("collisioncp: GameplayPivot requires a pivot to a static body")
		}
		body := a
		if a.GetType() == cp.BODY_STATIC {
			body = z
		}
		if b.gameplayPivot(body) != nil {
			return 0, errors.New("collisioncp: body already has a gameplay pivot")
		}
	}
	c := d.build(a, z)
	if d.Kind == Pin {
		d.Distance = c.Class.(*cp.PinJoint).Dist
		if d.Distance <= 0 || !finite(d.Distance) {
			return 0, errors.New("collisioncp: invalid pin length, use a pivot for coincident anchors")
		}
	}
	id := JointID(nextJoint.Add(1))
	b.installJoint(id, c, d)
	return id, nil
}

func (b *CpBackend) installJoint(id JointID, c *cp.Constraint, d JointDesc) {
	if b.joints == nil {
		b.joints = make(map[JointID]*managedJoint)
		b.byConstraint = make(map[*cp.Constraint]*managedJoint)
		b.degree = make(map[*cp.Body]int)
	}
	b.space.AddConstraint(c)
	j := &managedJoint{id: id, native: c, class: c.Class, desc: d}
	b.joints[id] = j
	b.byConstraint[c] = j
	b.degree[c.A()]++
	b.degree[c.B()]++
}

func (b *CpBackend) forgetJoint(j *managedJoint) {
	delete(b.joints, j.id)
	delete(b.byConstraint, j.native)
	for _, body := range []*cp.Body{j.native.A(), j.native.B()} {
		b.degree[body]--
		if b.degree[body] == 0 {
			delete(b.degree, body)
		}
	}
}

// Joint resolves a managed identity on its current backend. Stale IDs return nil.
func (b *CpBackend) Joint(id JointID) *cp.Constraint {
	if j := b.joints[id]; j != nil && b.space.ContainsConstraint(j.native) {
		return j.native
	}
	return nil
}

// RemoveJoint detaches a live joint. A stale ID or locked space returns false.
func (b *CpBackend) RemoveJoint(id JointID) bool {
	if spaceLocked(b.space) {
		return false
	}
	if c := b.Joint(id); c != nil {
		b.space.RemoveConstraint(c)
		b.forgetJoint(b.joints[id])
		return true
	}
	return false
}

var defaultTorque = reflect.ValueOf(cp.NewDampedRotarySpring(nil, nil, 0, 0, 0).Class.(*cp.DampedRotarySpring).SpringTorqueFunc).Pointer()

// Retain parameters without getters (notably gear phase and ratio), while
// reading mutable public native settings and the ratchet's current tooth.
func (j *managedJoint) snapshot() (JointDesc, float64, error) {
	c, d := j.native, j.desc
	var angle float64
	bad := func() (JointDesc, float64, error) {
		return JointDesc{}, 0, fmt.Errorf("collisioncp: nonportable state on joint %d", j.id)
	}
	base := nativeField[*cp.Constraint](c.Class, "Constraint")
	collide := nativeField[bool](c, "collideBodies")
	if c.Class != j.class || c.PreSolve != nil || c.PostSolve != nil || c.UserData != nil ||
		base == nil || *base != c || collide == nil {
		return bad()
	}
	d.OverrideLimits = true
	d.MaxForce, d.MaxBias, d.ErrorBias = c.MaxForce(), c.MaxBias(), c.ErrorBias()
	d.DisableCollision = !*collide
	switch k := c.Class.(type) {
	case *cp.PivotJoint:
		d.AnchorA, d.AnchorB = k.AnchorA, k.AnchorB
	case *cp.PinJoint:
		d.AnchorA, d.AnchorB, d.Distance = k.AnchorA, k.AnchorB, k.Dist
		if d.Distance <= 0 {
			return bad()
		}
	case *cp.SlideJoint:
		d.AnchorA, d.AnchorB, d.Min, d.Max = k.AnchorA, k.AnchorB, k.Min, k.Max
	case *cp.GrooveJoint:
		d.GrooveA, d.GrooveB, d.AnchorB = k.GrooveA, k.GrooveB, k.AnchorB
		if k.GrooveN != k.GrooveB.Sub(k.GrooveA).Normalize().Perp() {
			return bad()
		}
	case *cp.GearJoint:
	case *cp.RatchetJoint:
		d.Phase, d.RatchetStep, angle = k.Phase, k.Ratchet, k.Angle
	case *cp.RotaryLimitJoint:
		d.Min, d.Max = k.Min, k.Max
	case *cp.SimpleMotor:
		d.Rate = k.Rate
	case *cp.DampedSpring:
		if reflect.ValueOf(k.SpringForceFunc).Pointer() != reflect.ValueOf(cp.DefaultSpringForce).Pointer() {
			return bad()
		}
		d.AnchorA, d.AnchorB = k.AnchorA, k.AnchorB
		d.Rest, d.Stiffness, d.Damping = k.RestLength, k.Stiffness, k.Damping
	case *cp.DampedRotarySpring:
		if reflect.ValueOf(k.SpringTorqueFunc).Pointer() != defaultTorque {
			return bad()
		}
		d.Rest, d.Stiffness, d.Damping = k.RestAngle, k.Stiffness, k.Damping
	default:
		return bad()
	}
	if !d.valid() || !finite(angle) {
		return bad()
	}
	return d, angle, nil
}
