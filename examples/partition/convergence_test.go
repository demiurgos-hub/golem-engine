package partition_test

import (
	"context"
	"errors"
	"math"
	"math/rand"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	client "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/client"
	game "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	c "github.com/demiurgos-hub/golem-engine/golem-go-client"
	physics "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

type walkerState struct {
	x, y          float32
	steps, secret uint32
	owner         int64
}

type observer struct {
	*c.GameClient
	mu   sync.Mutex
	view map[int64]walkerState
}

func newObserver() *observer {
	o := &observer{view: map[int64]walkerState{}}
	em := client.NewEntityManager()
	update := func(e client.SyncedEntity) {
		w := e.(*client.SyncedWalker)
		o.mu.Lock()
		o.view[w.EntityID()] = walkerState{x: w.PosX(), y: w.PosY(), steps: w.Steps(), secret: w.Secret()}
		o.mu.Unlock()
	}
	em.OnSpawn(update)
	em.OnUpdate(update)
	em.OnRemove(func(id int64) { o.mu.Lock(); delete(o.view, id); o.mu.Unlock() })
	o.GameClient = c.NewGameClient(c.GameClientOptions{EntityManager: em, DecodeEntity: func(b []byte) (any, error) {
		msg := new(client.EntityUpdate)
		return msg, msg.Unmarshal(b)
	}})
	return o
}

// Crowds cross four regions at their common corner with deletions, respawns
// and teleports. Once they stop, every client must hold exactly the server's
// public state inside its field of interest.
func TestClientsConvergeAfterCrossings(t *testing.T) {
	const radius, margin, extent = 10, 2, 36
	const clients, actors = 16, 160
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	s, err := golem.NewPartitionedServer(
		golem.ServerConfig{Addr: addr, TickRate: 60, CellSize: 4, Transport: golem.TransportWebSocket, StateUpdateLane: golem.StateUpdateLaneStream},
		golem.PartitionConfig{Bounds: golem.Bounds{Min: golem.Point{X: -60, Y: -60}, Max: golem.Point{X: 60, Y: 60}}, WorkerFOI: radius + margin + 2,
			Sites: []golem.Point{{X: -30, Y: -30}, {X: 30, Y: -30}, {X: -30, Y: 30}, {X: 30, Y: 30}}})
	if err != nil {
		t.Fatal(err)
	}
	place := func(r *rand.Rand) float32 { return float32(r.Float64()*2*extent - extent) }
	var moving atomic.Bool
	var teleports atomic.Int64
	moving.Store(true)
	for i, w := range s.Workers() {
		game.NewWorkerRuntime(w)
		rng := rand.New(rand.NewSource(int64(i)))
		w.OnConnect(func(session *golem.Session) {
			x, y := -float32(rng.Float64())*extent, -float32(rng.Float64())*extent
			if i%2 == 1 {
				x = -x
			}
			if i/2 == 1 {
				y = -y
			}
			if err := w.SpawnAvatar(session, game.NewSyncedWalker(x, y, 0, 1), golem.AvatarOptions{FOIRadius: radius, FOIMargin: margin}); err != nil {
				t.Error(err)
			}
		})
		w.OnTick(func(_ float64, w *golem.Worker) {
			if !moving.Load() {
				return
			}
			for _, e := range w.All() {
				id, walker := e.EntityID(), e.(*game.SyncedWalker)
				_, avatar := w.Owner(id)
				roll := rng.Intn(1000)
				switch {
				case roll == 0:
					w.Teleport(id, golem.TeleportTarget{Position: physics.Vec3{X: place(rng), Y: place(rng)}})
					teleports.Add(1)
				case roll < 4 && !avatar:
					x, y := e.Position()
					w.DeleteEntity(id)
					if err := w.CreateEntity(game.NewSyncedWalker(x, y, 0, 9)); err != nil {
						t.Error(err)
					}
				case roll < 100:
					walker.SetSecret(walker.Secret() + 1)
				default:
					// A steady heading that turns now and then crosses borders often.
					angle := float64(id) + float64(w.Tick()/64)
					x, y := e.Position()
					x, y = x+float32(math.Cos(angle)*.4), y+float32(math.Sin(angle)*.4)
					x, y = max(-extent, min(extent, x)), max(-extent, min(extent, y))
					walker.SetPosition(x, y)
					// Steps change with the delta that the handoff overtakes. Losing
					// it stays visible until the next crossing.
					if id, _ := w.Partitioner().Locate(golem.Point{X: float64(x), Y: float64(y)}); id != w.ID() {
						walker.SetSteps(walker.Steps() + 1)
					}
				}
			}
		})
	}
	rng := rand.New(rand.NewSource(77))
	for range actors {
		x, y := place(rng), place(rng)
		id, _ := s.Partitioner().Locate(golem.Point{X: float64(x), Y: float64(y)})
		if err := s.Workers()[id].CreateEntity(game.NewSyncedWalker(x, y, 0, 9)); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	if err := s.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	var observers []*observer
	for range clients {
		o := newObserver()
		if err := o.Connect(ctx, c.ConnectOptions{Transport: c.TransportWebSocket, URL: "ws://" + addr + "/ws"}); err != nil {
			t.Fatal(err)
		}
		defer o.Disconnect()
		observers = append(observers, o)
	}
	time.Sleep(5 * time.Second)
	moving.Store(false)
	time.Sleep(700 * time.Millisecond)

	truth := map[int64]walkerState{}
	var transfers uint64
	for _, w := range s.Workers() {
		found := make(chan map[int64]walkerState, 1)
		if err := w.Post(func(local *golem.Server) {
			own := map[int64]walkerState{}
			for _, e := range local.All() {
				walker := e.(*game.SyncedWalker)
				x, y := e.Position()
				owner, _ := local.Owner(e.EntityID())
				own[e.EntityID()] = walkerState{x, y, walker.Steps(), walker.Secret(), owner}
			}
			found <- own
		}); err != nil {
			t.Fatal(err)
		}
		for id, v := range <-found {
			if _, twice := truth[id]; twice {
				t.Errorf("entity %d has two owners", id)
			}
			truth[id] = v
		}
		transfers += w.Stats().Transfers
	}
	if len(truth) != clients+actors || transfers < 100 || teleports.Load() == 0 {
		t.Fatalf("%d entities, %d transfers and %d teleports", len(truth), transfers, teleports.Load())
	}
	avatars := map[int64]bool{}
	for i, o := range observers {
		o.mu.Lock()
		var self int64
		for id, v := range o.view {
			if v.secret != 0 {
				if self != 0 {
					t.Errorf("client %d sees private fields of %d and %d", i, self, id)
				}
				self = id
			}
		}
		me, ok := truth[self]
		if !ok || me.owner == 0 || avatars[self] {
			t.Fatalf("client %d has no avatar of its own", i)
		}
		avatars[self] = true
		for id, want := range truth {
			got, seen := o.view[id]
			d := math.Hypot(float64(want.x-me.x), float64(want.y-me.y))
			if d < radius-.01 && !seen || d > radius+margin+.01 && seen {
				t.Errorf("client %d: entity %d at distance %.2f, visible %t", i, id, d, seen)
			}
			want.owner = 0
			if id != self {
				want.secret = 0
			}
			if seen && got != want {
				t.Errorf("client %d: entity %d is %+v, want %+v", i, id, got, want)
			}
			delete(o.view, id)
		}
		for id := range o.view {
			t.Errorf("client %d kept removed entity %d", i, id)
		}
		o.mu.Unlock()
	}
}
