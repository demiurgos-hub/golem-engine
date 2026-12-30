package collisionresolv

import (
	"sync"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
)

func TestTransferDirectShapes(t *testing.T) {
	a, b := New(), New()
	c := collision.Circle{R: 1}
	box := collision.AABB{W: 4, H: 2}
	a.Add(1, box, 1, 2, true)
	a.Update(1, 2, 3)
	a.Add(2, c, 2, 1, false)
	a.Update(2, 5, 3)
	proxy, err := a.ProjectBody(2)
	if err != nil {
		t.Fatal(err)
	}
	a.Update(2, 6, 3)
	if err := proxy(b, nil); err != nil {
		t.Fatal(err)
	}
	if b.entries[2].shape.Position().X != 5 {
		t.Fatal("live projection")
	}
	b.Add(3, box, 1, 2, false)
	b.Update(3, 6, 3)
	move := collision.Transfer{Members: []collision.TransferMember{{ID: 1}, {ID: 2, ReplaceReplica: true}}}
	if _, err := a.probeMigration(nil, move); err == nil {
		t.Fatal("missing destination")
	}
	if _, err := a.probeMigration(b, move); err == nil {
		t.Fatal("missed contained final member")
	}
	if len(a.entries) != 2 || len(b.entries) != 2 {
		t.Fatal("partial rejection")
	}
	b.Update(3, 8.5, 3)
	move.MaxPenetration = .5
	stage, err := a.probeMigration(b, move)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.entries) != 2 || len(b.entries) != 2 {
		t.Fatal("published speculative state")
	}
	b.Update(3, 8, 3)
	if stage.Validate() == nil {
		t.Fatal("missed changed placement")
	}
	b.Update(3, 8.5, 3)
	if err := stage.Validate(); err != nil {
		t.Fatal(err)
	}
	b.Remove(2)
	stage.Commit()
	if len(a.entries) != 0 || b.entries[2].shape.Position().X != 6 || b.entries[1].shape.Position().Y != 3 {
		t.Fatal("wrong positions")
	}
	if s, l, m, tr, ok := b.ShapeFor(1); !ok || s != box || !tr || l != 1 || m != 2 {
		t.Fatal("lost direct registration")
	}
	move.Teleport = true
	move.Members[0].Position = collision.Vec2{X: 8.5, Y: 3}
	move.Members[1].Position = collision.Vec2{X: 2, Y: 3}
	move.Members[1].Filter = &collision.LayerFilter{Layer: 4, Mask: 8}
	stage, err = b.probeMigration(b, move)
	if err != nil {
		t.Fatal(err)
	}
	stage.Commit()
	if b.entries[2].layer != 4 || b.entries[2].mask != 8 || b.entries[1].shape.Position().X != 8.5 {
		t.Fatal("local teleport")
	}
}

func TestTransferCoincidentAndFiltered(t *testing.T) {
	a, b := New(), New()
	for _, shape := range []collision.Shape{collision.Circle{R: 1}, collision.AABB{W: 2, H: 2}} {
		a.Add(1, shape, 1, 2, false)
		b.Add(2, shape, 2, 1, false)
		if a.LandingTest(1)(b, 0, 0, 1.99) || !a.LandingTest(1)(b, 0, 0, 2) {
			t.Fatal("coincident depth")
		}
		b.Set(2, shape, 2, 0, false)
		if !a.LandingTest(1)(b, 0, 0, 0) {
			t.Fatal("ignored mask")
		}
		b.Set(2, shape, 2, 1, true)
		if !a.LandingTest(1)(b, 0, 0, 0) {
			t.Fatal("blocked by trigger")
		}
	}
}

func TestCrossingRetainsOnlyExistingOverlaps(t *testing.T) {
	src, dst := New(), New()
	shape := collision.Circle{R: .5}
	src.Add(1, shape, 1, 2, false)
	dst.Add(2, shape, 2, 1, false)
	dst.Update(2, .75, 0)
	move := collision.Transfer{Members: []collision.TransferMember{{ID: 1}}}
	reject := func() {
		t.Helper()
		if _, err := src.probeMigration(dst, move); err == nil {
			t.Fatal("allowed obstructed landing")
		}
	}
	reject()
	src.Add(2, shape, 2, 1, true)
	src.Update(2, .75, 0)
	reject()
	src.Set(2, shape, 2, 0, false)
	reject()
	src.Set(2, shape, 2, 1, false)
	move.SameEntity = func(int64) bool { return false }
	reject()
	move.SameEntity = nil
	stage, err := src.probeMigration(dst, move)
	if err != nil {
		t.Fatal(err)
	}
	dst.Update(2, .5, 0)
	if stage.Validate() == nil {
		t.Fatal("missed deeper penetration")
	}
	dst.Update(2, .75, 0)
	move.Teleport = true
	reject()
	move.MaxPenetration = .25
	if _, err := src.probeMigration(dst, move); err != nil {
		t.Fatal(err)
	}
}

func TestProjectionCannotReplaceLocalShape(t *testing.T) {
	a, b := New(), New()
	a.Add(1, collision.Circle{R: 1}, 1, 1, false)
	b.Add(1, collision.Circle{R: 2}, 1, 1, false)
	proxy, err := a.ProjectBody(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := proxy(b, nil); err == nil {
		t.Fatal("overwrote a local shape")
	}
	move := collision.Transfer{Members: []collision.TransferMember{{ID: 1, ReplaceReplica: true}}}
	if _, err := a.probeMigration(b, move); err == nil {
		t.Fatal("replaced a non-replica")
	}
	if b.entries[1].origShape != (collision.Circle{R: 2}) {
		t.Fatal("changed original")
	}
	b.Remove(1)
	if err := proxy(b, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.probeMigration(New(), move); err == nil {
		t.Fatal("promoted a proxy")
	}
	b.RemoveProjection(1)
	if _, ok := b.entries[1]; ok {
		t.Fatal("left the remote shape installed")
	}
	if err := proxy(b, nil); err != nil {
		t.Fatal(err)
	}
	b.Add(1, collision.Circle{R: 3}, 1, 1, false)
	b.RemoveProjection(1)
	if b.entries[1].origShape != (collision.Circle{R: 3}) {
		t.Fatal("cleanup removed a local replacement")
	}
}

func TestTransferConcurrentWorkers(t *testing.T) {
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			a, b := New(), New()
			a.Add(1, collision.Circle{R: 1}, 1, 1, false)
			a.Add(2, collision.AABB{W: 1, H: 1}, 1, 1, true)
			for range 30 {
				stage, err := a.probeMigration(b, collision.Transfer{Members: []collision.TransferMember{{ID: 1}, {ID: 2}}})
				if err != nil {
					t.Error(err)
					return
				}
				stage.Commit()
				b.Step(.01)
				a, b = b, a
			}
		})
	}
	wg.Wait()
}

// Exercise the destination against the exported image while retaining
// the ability to inject source changes before committing the test move.
func (b *ResolvBackend) probeMigration(dst collision.Backend, move collision.Transfer) (collision.TransferStage, error) {
	if b == dst {
		return b.PrepareLocal(move)
	}
	image, park, err := b.ExportMigration(move.Members, nil)
	if err != nil || image == nil {
		return collision.TransferStage{}, err
	}
	stage, err := image.Stage(dst, move)
	if err != nil {
		return collision.TransferStage{}, err
	}
	validate, commit := stage.Validate, stage.Commit
	stage.Validate = func() error {
		if err := park.Suspend(); err != nil {
			return err
		}

		return validate()
	}
	stage.Commit = func() {
		if err := park.Suspend(); err != nil {
			panic(err)
		}
		commit()
		park.Retire()
	}
	return stage, nil
}
