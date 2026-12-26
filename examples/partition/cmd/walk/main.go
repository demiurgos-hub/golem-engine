// Command walk runs a local server with two connected players in either demo world.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/demiurgos-hub/golem-engine/examples/partition/internal/demo"
	c "github.com/demiurgos-hub/golem-engine/golem-go-client"
)

func main() {
	world := flag.String("world", "2d", "2d (Chipmunk) or 3d (Box3D)")
	flag.Parse()
	if *world != "2d" && *world != "3d" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*world == "3d"); err != nil {
		log.Fatal(err)
	}
}

func run(dim3 bool) error {
	s, addr, err := demo.NewGame(dim3, func(err error) { log.Print(err) })
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	if err = s.WaitReady(ctx); err != nil {
		return err
	}

	var players [2]*demo.Player
	var poses [2]atomic.Pointer[demo.Observation]
	for i := range players {
		ready := make(chan struct{})
		players[i] = demo.NewPlayer(dim3, func(v demo.Observation) {
			if v.Secret != 0 && poses[i].Swap(&v) == nil {
				close(ready)
			}
		})
		if err = players[i].Connect(ctx, c.ConnectOptions{Transport: c.TransportWebSocket, URL: "ws://" + addr + "/ws"}); err != nil {
			return err
		}
		defer players[i].Disconnect()
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			return fmt.Errorf("player %d did not spawn", i+1)
		}
	}

	fmt.Println("1/2 select player   a/d walk   t teleport   r return   w try wall   q quit")
	fmt.Println("Press Enter after each command. The first boundary is at x=0.")
	input := bufio.NewScanner(os.Stdin)
	selected := 0
	for {
		fmt.Printf("x = [%.2f, %.2f]    transfers = [%d, %d, %d]    player %d > ",
			poses[0].Load().X, poses[1].Load().X, s.Workers()[0].Stats().Transfers, s.Workers()[1].Stats().Transfers, s.Workers()[2].Stats().Transfers, selected+1)
		if !input.Scan() {
			return input.Err()
		}
		cmd := strings.TrimSpace(input.Text())
		v := poses[selected].Load()
		player := players[selected]
		switch cmd {
		case "q":
			return nil
		case "1", "2":
			selected = int(cmd[0] - '1')
			continue
		case "a", "d":
			dir := float32(1)
			if cmd == "a" {
				dir = -1
			}
			if v.X+dir*3 < -19 || v.X+dir*3 > 89 {
				fmt.Println("Map edge")
				continue
			}
			if err := player.Walk(player.GameClient, v.ID, dir); err != nil {
				return err
			}
			time.Sleep(700 * time.Millisecond)
			if err := player.Walk(player.GameClient, v.ID, 0); err != nil {
				return err
			}
		case "t", "r", "w":
			x := map[string]float32{"t": 70, "r": -2, "w": 12}[cmd]
			jumpCtx, stop := context.WithTimeout(ctx, 2*time.Second)
			err := demo.Jump(jumpCtx, s, v.ID, x)
			stop()
			if err != nil {
				fmt.Println("Teleport rejected", err)
			}
		default:
			continue
		}
		time.Sleep(100 * time.Millisecond)
	}
}
