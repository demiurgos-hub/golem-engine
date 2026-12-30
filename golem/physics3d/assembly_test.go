package physics3d

import (
	"errors"
	"testing"
)

func TestAssemblyLocalReferences(t *testing.T) {
	valid := func() Assembly {
		body := CheckpointBody{Description: DefaultBody(FreeDynamic)}
		return Assembly{
			Bodies: []CheckpointBody{body, body}, Shapes: []ShapeDesc{{Kind: Sphere, Radius: 1}},
			Colliders: []AssemblyCollider{{Body: 0}, {Body: 1}},
			Joints:    []AssemblyJoint{{A: 1, B: 0}},
		}
	}
	if err := valid().Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Assembly){
		func(a *Assembly) { a.Colliders[0].Body = -1 },
		func(a *Assembly) { a.Colliders[0].Shape = 1 },
		func(a *Assembly) { a.Colliders = nil },
		func(a *Assembly) { a.Joints[0].B = 2 },
		func(a *Assembly) { a.Joints[0].A = 0 },
		func(a *Assembly) { a.Joints[0].Description.A.Index = 4 },
		func(a *Assembly) { a.Bodies[1].ExternalVelocity.X = 1 },
		func(a *Assembly) { a.Bodies[0].Forces = []CheckpointForce{{Point: Vec3{Z: 5000}}} },
	} {
		a := valid()
		mutate(&a)
		if err := a.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid record accepted: %v", err)
		}
	}
	a := valid()
	a.Bodies[1].Description = DefaultBody(Static)
	if !errors.Is(a.Validate(), ErrUnsupported) {
		t.Fatal("accepted a static attachment")
	}
}
