package partition_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/examples/partition/internal/demo"
	c "github.com/demiurgos-hub/golem-engine/golem-go-client"
)

type player struct {
	*demo.Player
	updates chan demo.Observation
}

func newPlayer(dim3 bool) *player {
	updates := make(chan demo.Observation, 2048)
	return &player{demo.NewPlayer(dim3, func(v demo.Observation) { updates <- v }), updates}
}

func TestWalkAcrossBoundary(t *testing.T) {
	for _, dim := range []string{"2d", "3d"} {
		t.Run(dim, func(t *testing.T) {
			s, addr, err := demo.NewGame(dim == "3d", func(err error) { t.Error(err) })
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			done := make(chan error, 1)
			go func() { done <- s.Run(ctx) }()
			defer func() {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			}()
			if err = s.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}
			a, b := newPlayer(dim == "3d"), newPlayer(dim == "3d")
			for _, player := range []*player{a, b} {
				if err = player.Connect(ctx, c.ConnectOptions{Transport: c.TransportWebSocket, URL: "ws://" + addr + "/ws"}); err != nil {
					t.Fatal(err)
				}
				defer player.Disconnect()
			}
			wait := func(player *player, id int64, check func(demo.Observation) bool) {
				t.Helper()
				var last demo.Observation
				for {
					select {
					case v := <-player.updates:
						if v.ID != id {
							continue
						}
						last = v
						if check(v) {
							return
						}
					case <-ctx.Done():
						t.Fatalf("missing update %d, last %+v", id, last)
					}
				}
			}
			wait(a, 2, func(v demo.Observation) bool { return v.Secret == 0 })
			wait(b, 1, func(v demo.Observation) bool { return v.Secret == 0 })
			if err := demo.Jump(ctx, s, 1, 12); err == nil || ctx.Err() != nil {
				t.Fatalf("expected rejection at wall, got %v", err)
			}
			if err = a.Walk(a.GameClient, 1, 1); err != nil {
				t.Fatal(err)
			}
			wait(a, 1, func(v demo.Observation) bool { return v.X > .15 && v.Secret == 1 })
			wait(b, 1, func(v demo.Observation) bool { return v.X > .15 && v.Secret == 0 })
			if err = a.Walk(a.GameClient, 1, -1); err != nil {
				t.Fatal(err)
			}
			wait(a, 1, func(v demo.Observation) bool { return v.X < -.15 && v.Steps == 2 && v.Secret == 1 })

			if err = a.Walk(a.GameClient, 1, 0); err != nil {
				t.Fatal(err)
			}
			wait(a, 1, func(v demo.Observation) bool { return v.Steps == 3 && v.X < 0 })
			if err = demo.Jump(ctx, s, 1, 70); err != nil {
				t.Fatal(err)
			}
			wait(a, 1, func(v demo.Observation) bool { return v.X > 69 && v.Secret == 1 })
			if err = demo.Jump(ctx, s, 1, -2); err != nil {
				t.Fatal(err)
			}
			wait(a, 1, func(v demo.Observation) bool { return v.X < 0 && v.Steps == 3 && v.Secret == 1 })
			wait(b, 1, func(v demo.Observation) bool { return v.X < -1.9 && v.Steps == 3 && v.Secret == 0 })
			for _, w := range s.Workers() {
				if w.Stats().Transfers == 0 {
					t.Errorf("no transfer from %d", w.ID())
				}
			}
		})
	}
}
