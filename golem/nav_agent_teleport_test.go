package golem

import (
	"errors"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestNavAgentOrdinaryGroupTeleport(t *testing.T) {
	s := NewServer(ServerConfig{})
	s.SetNavBackend(&navAgentBackend{reachable: true})
	w := s.Worker()
	agents := [2]NavAgent{{Speed: 1}, {Speed: 1}}
	for i := range agents {
		e := &navAgentEntity{stubEntity: stubEntity{id: int64(i + 1)}, x: float32(i)}
		if err := s.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		agents[i].Bind(e)
		if !agents[i].SetDestination(s, 100, 0) {
			t.Fatal("no path")
		}
		agents[i].Tick(1)
	}
	if err := w.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	blocked := errors.New("blocked")
	w.AdmitTransfer(func(id int64, _ Point) error {
		if id == 2 {
			return blocked
		}
		return nil
	})
	target := TeleportTarget{Position: p.Vec3{X: 20}}
	if err := <-w.Teleport(1, target); !errors.Is(err, blocked) {
		t.Fatalf("rejected teleport: %v", err)
	}
	for i := range agents {
		a := &agents[i]
		if vx, _ := a.Velocity(); !a.HasPath() || vx != 1 {
			t.Fatalf("rejection stopped agent %d", i)
		}
		a.Tick(1)
		if x, _ := a.entity.Position(); x != float32(i+2) {
			t.Fatalf("rejection changed agent %d movement: x=%g", i, x)
		}
	}
	w.AdmitTransfer(nil)
	if err := <-w.Teleport(1, target); err != nil {
		t.Fatal(err)
	}
	for i := range agents {
		a := &agents[i]
		if vx, vy := a.Velocity(); a.HasPath() || vx != 0 || vy != 0 {
			t.Fatalf("teleported agent %d still moving", i)
		}
		a.Tick(1)
		if x, _ := a.entity.Position(); x != float32(i+20) {
			t.Fatalf("teleported agent %d resumed old path: x=%g", i, x)
		}
	}
}

func TestNavAgentOrdinaryPathRegistration(t *testing.T) {
	s := NewServer(ServerConfig{})
	s.SetNavBackend(&navAgentBackend{reachable: true})
	e := &navAgentEntity{stubEntity: stubEntity{id: 1}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	a := &NavAgent{Speed: 2}
	a.Bind(e)
	if s.worker.paths != nil {
		t.Fatal("allocated tracking before any path")
	}
	for _, stop := range []func(){a.ResetPath, func() { a.Tick(1) }, func() { s.DeleteEntity(1) }} {
		if !a.SetDestination(s, 1, 0) || s.worker.paths[1] != a {
			t.Fatal("missing active path")
		}
		stop()
		if len(s.worker.paths) != 0 {
			t.Fatal("retained inactive path")
		}
	}
}
