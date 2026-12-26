// Package demo connects two players to a server with a third, distant landing area.
package demo

import (
	"context"
	"net"

	"github.com/demiurgos-hub/golem-engine/examples/partition/world2d"
	flat "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/client"
	"github.com/demiurgos-hub/golem-engine/examples/partition/world3d"
	solid "github.com/demiurgos-hub/golem-engine/examples/partition/world3d/client"
	"github.com/demiurgos-hub/golem-engine/golem"
	c "github.com/demiurgos-hub/golem-engine/golem-go-client"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

type Observation struct {
	ID            int64
	X             float32
	Steps, Secret uint32
}
type Player struct {
	*c.GameClient
	Walk func(*c.GameClient, int64, float32) error
}

// NewPlayer connects the generated client callbacks to an observer.
func NewPlayer(dim3 bool, observeUpdate func(Observation)) *Player {
	a := &Player{}
	if dim3 {
		client := solid.CreateClient()
		a.GameClient = client.GameClient
		a.Walk = solid.SendWalk
		observe := func(e solid.SyncedEntity) {
			v := e.(*solid.SyncedWalker)
			observeUpdate(Observation{v.EntityID(), v.PosX(), v.Steps(), v.Secret()})
		}
		client.Entities.OnSpawn(observe)
		client.Entities.OnUpdate(observe)
	} else {
		client := flat.CreateClient()
		a.GameClient = client.GameClient
		a.Walk = flat.SendWalk
		observe := func(e flat.SyncedEntity) {
			v := e.(*flat.SyncedWalker)
			observeUpdate(Observation{v.EntityID(), v.PosX(), v.Steps(), v.Secret()})
		}
		client.Entities.OnSpawn(observe)
		client.Entities.OnUpdate(observe)
	}
	return a
}

// NewGame builds a local game. The first two sessions spawn near x=0.
// The last Worker starts beyond both of their fields of interest.
func NewGame(dim3 bool, report func(error)) (*golem.Server, string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	addr := ln.Addr().String()
	ln.Close()
	cfg := golem.ServerConfig{Addr: addr, TickRate: 50, CellSize: 4, Transport: golem.TransportWebSocket, StateUpdateLane: golem.StateUpdateLaneStream}
	s, err := golem.NewPartitionedServer(cfg, golem.PartitionConfig{
		Bounds: golem.Bounds{Min: golem.Point{X: -20, Y: -20}, Max: golem.Point{X: 90, Y: 20}},
		Sites:  []golem.Point{{X: -10}, {X: 10}, {X: 70}}, WorkerFOI: 12})
	if err != nil {
		return nil, "", err
	}
	if dim3 {
		err = world3d.Configure(s, report)
	} else {
		world2d.Configure(s, report)
	}
	return s, addr, err
}

// Jump runs a server-side teleport from outside the game loop and waits for its result.
func Jump(ctx context.Context, s *golem.Server, id int64, x float32) error {
	ch := make(chan (<-chan error), 1)
	err := golem.SendRequest(s.Workers()[0], id, x, func(w *golem.Worker, e golem.Entity, x float32) {
		ch <- w.Teleport(e.EntityID(), golem.TeleportTarget{Position: p.Vec3{X: x, Y: 1}})
	})
	if err != nil {
		return err
	}
	select {
	case result := <-ch:
		select {
		case err := <-result:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}
