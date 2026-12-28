package box3d

import (
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestWorkerContactCollider(t *testing.T) {
	w, err := New(p.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	d := p.DefaultBody(p.Kinematic)
	d.Owner = 17
	body, err := w.CreateBody(d)
	if err != nil {
		t.Fatal(err)
	}
	shape, err := w.CreateShape(p.ShapeDesc{Kind: p.Sphere, Radius: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, owner := range []int64{0, 21} {
		c := p.DefaultCollider(body, shape)
		c.Owner = owner
		if _, err := w.CreateCollider(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Synchronize(); err != nil {
		t.Fatal(err)
	}
	image, from, err := w.CaptureAssembly([]p.BodyHandle{body})
	if err != nil {
		t.Fatal(err)
	}
	to, err := w.ImportAssembly(image)
	if err != nil {
		t.Fatal(err)
	}
	for _, handles := range []p.AssemblyHandles{from, to} {
		for i, want := range []int64{17, 21} {
			if owner, index, ok := w.WorkerContactCollider(handles.Colliders[i]); !ok || owner != want || index != i {
				t.Fatalf("collider %d: owner %d, index %d, ok %v", i, owner, index, ok)
			}
		}
	}
	if err := w.DestroyBody(body, p.Teleported); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := w.WorkerContactCollider(from.Colliders[0]); ok {
		t.Fatal("looked up a retired collider")
	}
}
