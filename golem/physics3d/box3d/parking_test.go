package box3d_test

import (
	"errors"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"reflect"
	"testing"
)

func TestParkAssembly(t *testing.T) {
	for _, awake := range []bool{false, true} {
		w := motionWorld(t)
		d := p.DefaultBody(p.FreeDynamic)
		d.Owner = 1
		d.Awake = awake
		if awake {
			d.LinearVelocity.X = 3
		}
		h, err := w.CreateBody(d)
		if err != nil {
			t.Fatal(err)
		}
		shape, err := w.CreateShape(p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 1, Y: 1, Z: 1}})
		if err != nil {
			t.Fatal(err)
		}
		c, err := w.CreateCollider(p.DefaultCollider(h, shape))
		if err != nil {
			t.Fatal(err)
		}
		if awake {
			if err = w.ApplyForce(h, p.Vec3{X: 2}, p.Vec3{}); err != nil {
				t.Fatal(err)
			}
		}
		if err = w.Synchronize(); err != nil {
			t.Fatal(err)
		}
		before, handles, err := w.CaptureAssembly([]p.BodyHandle{h})
		if err != nil {
			t.Fatal(err)
		}
		if err = w.ParkAssembly(handles); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(w.SetPose(h, p.Identity()), p.ErrStale) || !errors.Is(w.DestroyCollider(c, p.Deleted), p.ErrStale) {
			t.Fatal("unfenced mutation")
		}
		if err = w.Synchronize(); err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			f, err := w.Simulate(p.Frame{ID: uint64(i + 1), Delta: .02})
			if err != nil || len(f.Bodies) != 0 || len(f.Events) != 0 {
				t.Fatal(f, err)
			}
			if err = w.Accept(f.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err = w.ResumeAssembly(handles); err != nil {
			t.Fatal(err)
		}
		if err = w.Synchronize(); err != nil {
			t.Fatal(err)
		}
		after, restored, err := w.CaptureAssembly([]p.BodyHandle{h})
		if err != nil || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(handles, restored) {
			t.Fatal(before, after, err)
		}
	}
}
