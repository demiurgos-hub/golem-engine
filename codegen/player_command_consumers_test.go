package codegen

import (
	"os"
	"testing"
)

func TestGeneratedPlayerCommandRouting(t *testing.T) {
	dir := t.TempDir()
	writeGoConsumerModule(t, dir, "playertest")
	writeConsumerFile(t, dir, "golem.yaml", `entity_schema: schemas/entities
command_schema: schemas/commands
simulation: {dimensions: 2}
proto: {package: playertest, out: entities.proto}
integrations:
  go-server: {out: server, package: server}
  go-client: {out: client, package: client}
`)
	writeConsumerFile(t, dir, "schemas/entities/unit.yaml", "entity: Unit\nvars: {}\n")
	writeConsumerFile(t, dir, "schemas/entities/other.yaml", "entity: Other\nvars: {}\n")
	writeConsumerFile(t, dir, "schemas/commands/act.yaml", "command: Act\ntarget: entity\nentity_type: Unit\nfields: {data: bytes, seq: int32}\n")
	writeConsumerFile(t, dir, "schemas/commands/mark.yaml", "command: Mark\nfields: {seq: int32}\n")
	for _, name := range []string{"Touch", "Missing"} {
		writeConsumerFile(t, dir, "schemas/commands/"+name+".yaml", "command: "+name+"\ntarget: entity\nentity_type: Unit\nfields: {}\n")
	}
	if err := Bake(dir); err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, dir, "server/player_test.go", goPlayerCommandContract)
	runConsumer(t, dir, "go", "mod", "tidy")
	runConsumer(t, dir, "go", "vet", "./...")
	args := []string{"test", "-count=1"}
	if os.Getenv("GOLEM_CONSUMER_RACE") == "1" {
		args = append(args, "-race")
	}
	runConsumer(t, dir, "go", append(args, "./...")...)
}

const goPlayerCommandContract = `package server_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/physics3d"
	gc "github.com/demiurgos-hub/golem-engine/golem-go-client"
	"playertest/client"
	"playertest/server"
)

type pet struct {
	*server.SyncedUnit
	events chan string
}

func (p *pet) OnActCommand(sender int64, cmd *server.ActCommand) {
	p.events <- fmt.Sprintf("receiver:%d:%d", p.Server().Worker().ID(), cmd.Seq)
}

func (p *pet) OnTouchCommand(sender int64, cmd *server.TouchCommand) {
	p.events <- "touch"
}

func TestOrdinaryDirectDispatch(t *testing.T) {
	s, rt := server.NewServer(golem.ServerConfig{})
	e := server.NewSyncedUnit(0, 0, 1)
	if err := s.CreateEntity(e, 51); err != nil { t.Fatal(err) }
	calls := 0
	rt.Commands.OnAct(func(sender int64, target *server.SyncedUnit, cmd *server.ActCommand) {
		if sender != 51 || target != e || cmd.Seq != 1 { t.Error("ordinary delivery") }
		calls++
	})
	for _, id := range []int64{52, 51} {
		if err := rt.Commands.Dispatch(id, client.BuildActCommand(1, nil, 1).Marshal()); err != nil { t.Fatal(err) }
	}
	if err := rt.Commands.Dispatch(51, client.BuildMissingCommand(1).Marshal()); err != nil { t.Fatal(err) }
	if calls != 1 || s.WorkerMessagingStats().Accepted != 0 { t.Fatal(calls) }
}

func receive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-ctx.Done():
		t.Fatal("timeout waiting for delivery")
		panic("unreachable")
	}
}

func TestPlayerRouting(t *testing.T) {
	for _, scenario := range []string{"WebSocket", "WebTransport", "WebSocketBacklog"} {
		t.Run(scenario, func(t *testing.T) { run(t, scenario) })
	}
}

func run(t *testing.T, scenario string) {
	datagrams := scenario == "WebTransport"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := golem.ServerConfig{TickRate: 100, CellSize: 5, DevSelfSignedCert: true}
	var opts gc.ConnectOptions
	if datagrams {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil { t.Fatal(err) }
		cfg.Addr = pc.LocalAddr().String()
		pc.Close()
		opts = gc.ConnectOptions{Transport: gc.TransportWebTransport, URL: "https://"+cfg.Addr+"/wt", TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	} else {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil { t.Fatal(err) }
		cfg.Addr = ln.Addr().String()
		ln.Close()
		cfg.Transport = golem.TransportWebSocket
		cfg.StateUpdateLane = golem.StateUpdateLaneStream
		opts = gc.ConnectOptions{Transport: gc.TransportWebSocket, URL: "ws://"+cfg.Addr+"/ws"}
	}
	s, err := golem.NewPartitionedServer(cfg, golem.PartitionConfig{
		Bounds: golem.Bounds{Min:golem.Point{X:-150,Y:-50}, Max:golem.Point{X:150,Y:50}},
		Sites: []golem.Point{{X:-100},{},{X:100}}, WorkerFOI:15,
	})
	if err != nil { t.Fatal(err) }
	workers := s.Workers()
	origin, remote := workers[0], workers[2]
	events := make(chan string, 512) // fit the whole backlog test even if an assertion fails
	connected := make(chan int64, 1)
	origin.OnConnect(func(sess *golem.Session) {
		if err := origin.SpawnAvatar(sess, server.NewSyncedUnit(-100, 0, 1), golem.AvatarOptions{}); err != nil { t.Error(err) }
		if err := origin.CreateEntity(server.NewSyncedUnit(-101, 0, 5), sess.ID); err != nil { t.Error(err) }
		if err := origin.SetAuthorityGroup(1, 5); err != nil { t.Error(err) }
		connected <- sess.ID
	})
	for _, w := range workers {
		_ = server.NewCommandRouter(w.Server) // A subsequent explicit binding takes precedence.
		r := server.NewWorkerRuntime(w).Commands
		r.BindAllHandlers(func(sess *golem.Session, err error) {
			if errors.Is(err, golem.ErrWorkerBusy) {
				events <- "busy"
				return
			}
			if !errors.Is(err, golem.ErrPlayerCommandHandler) { t.Error(err) }
			events <- fmt.Sprintf("error:%d", w.ID())
		})
		r.OnAct(func(sender int64, target *server.SyncedUnit, cmd *server.ActCommand) {
			if sender == 0 || target.Server() != w.Server || cmd.EntityId != target.EntityID() ||
				w.AuthorityGeneration(cmd.EntityId) == 0 || len(cmd.Data) != 1 || cmd.Data[0] != byte(cmd.Seq) {
				t.Error("wrong sender, payload or Worker")
			}
			if owner, ok := w.Owner(target.EntityID()); !ok || owner != sender { t.Error("unauthorized") }
			if cmd.Seq == 2 && !datagrams {
				// All later frames are already admitted. None of these changes
				// should allow a stale or previously forged input to run.
				w.SetOwner(6, 0)
				w.SetOwner(6, sender)
				w.DeleteEntity(7)
				if err := w.CreateEntity(server.NewSyncedUnit(100, 0, 7), sender); err != nil { t.Error(err) }
				w.SetOwner(3, sender)
			}
			events <- fmt.Sprintf("act:%d:%d", w.ID(), cmd.Seq)
		})
		r.OnMark(func(sender int64, cmd *server.MarkCommand) {
			events <- fmt.Sprintf("mark:%d:%d", w.ID(), cmd.Seq)
		})
		if w != remote {
			r.OnMissing(func(int64, *server.SyncedUnit, *server.MissingCommand) { t.Error("source handled remote command") })
		}
		// Constructing extra helpers must leave the bound router in place.
		_ = server.NewCommandRouter(w.Server)
		_ = server.NewWorkerRuntime(w)
		w.OnDisconnect(func(sess *golem.Session) {
			if _, ok := w.Avatar(sess.ID); !ok { t.Error("lost avatar") }
			events <- fmt.Sprintf("disconnect:%d", w.ID())
		})
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) { t.Error(err) }
	}()
	if err := s.WaitReady(ctx); err != nil { t.Fatal(err) }
	var socket *gc.WebSocketChannel
	var game *client.Client
	if datagrams {
		game = client.CreateClient()
		if err := game.Connect(ctx, opts); err != nil { t.Fatal(err) }
		defer game.Disconnect()
	} else {
		socket, err = gc.DialWebSocket(ctx, opts)
		if err != nil { t.Fatal(err) }
		defer socket.Close()
	}
	sender := receive(t, ctx, connected)
	ready, release := make(chan struct{}), make(chan struct{})
	if err := remote.Post(func(*golem.Server) {
		for _, entity := range []golem.Entity{
			&pet{server.NewSyncedUnit(100, 0, 2), events},
			server.NewSyncedUnit(100, 0, 3), server.NewSyncedOther(100, 0, 4),
			server.NewSyncedUnit(100, 0, 6), server.NewSyncedUnit(100, 0, 7),
		} {
			owner := sender
			if entity.EntityID() == 3 { owner++ }
			if err := remote.CreateEntity(entity, owner); err != nil { t.Error(err) }
		}
		close(ready)
		select { case <-release: case <-ctx.Done(): }
	}); err != nil { t.Fatal(err) }
	receive(t, ctx, ready)
	expect := func(want ...string) {
		t.Helper()
		for _, item := range want {
			if actual := receive(t, ctx, events); actual != item { t.Fatalf("got %q, want %q", actual, item) }
		}
	}
	waitAdmission := func() {
		t.Helper()
		for origin.WorkerMessagingStats().Accepted == 0 {
			select { case <-ctx.Done(): t.Fatal("remote command was not admitted"); case <-time.After(time.Millisecond): }
		}
	}
	if datagrams {
		if err := client.SendActOrdered(game.GameClient, 2, []byte{2}, 2); err != nil { t.Fatal(err) }
		waitAdmission()
		if err := client.SendMarkOrdered(game.GameClient, 3); err != nil { t.Fatal(err) }
		if err := client.SendMark(game.GameClient, 4); err != nil { t.Fatal(err) }
		expect("mark:0:4")
		close(release)
		expect("receiver:2:2", "act:2:2", "mark:0:3")
		if err := client.SendAct(game.GameClient, 2, []byte{5}, 5); err != nil { t.Fatal(err) }
		expect("receiver:2:5", "act:2:5")
		game.Disconnect()
		expect("disconnect:0")
		return
	}
	act := func(id int64, seq int32) []byte {
		return client.BuildActCommand(id, []byte{byte(seq)}, seq).Marshal()
	}
	if scenario == "WebSocketBacklog" {
		// One in flight, 255 waiting, three over the limit. The overload
		// diagnostic must leave the connection and admitted prefix intact.
		packet := client.ClientPacket{Frames: [][]byte{act(2, 1)}}
		for range 258 {
			packet.Frames = append(packet.Frames, client.BuildMarkCommand(0).Marshal())
		}
		if err := socket.Send(packet.Marshal()); err != nil { t.Fatal(err) }
		expect("busy", "busy", "busy")
		close(release)
		expect("receiver:2:1", "act:2:1")
		for range 255 { expect("mark:0:0") }
		if err := socket.Send((&client.ClientPacket{Frames: [][]byte{act(1, 3)}}).Marshal()); err != nil { t.Fatal(err) }
		expect("act:0:3")
		return
	}
	packet := client.ClientPacket{Frames: [][]byte{
		act(1, 1), act(2, 2), act(0, 99), act(-1, 99), act(3, 99), act(4, 99),
		act(6, 99), act(7, 99), client.BuildMarkCommand(3).Marshal(), act(5, 4),
		client.BuildMissingCommand(2).Marshal(), client.BuildTouchCommand(2).Marshal(),
	}}
	if err := socket.Send(packet.Marshal()); err != nil { t.Fatal(err) }
	if err := socket.Send((&client.ClientPacket{Frames: [][]byte{act(1, 5)}}).Marshal()); err != nil { t.Fatal(err) }
	expect("act:0:1")
	waitAdmission()
	// The avatar group migrates while the other Worker is stalled. Post
	// also guarantees the entire mixed packet has been decoded first.
	transfer := make(chan (<-chan error), 1)
	if err := origin.Post(func(*golem.Server) {
		transfer <- origin.Teleport(1, golem.TeleportTarget{Position: physics3d.Vec3{X:0}})
	}); err != nil { t.Fatal(err) }
	if err := receive(t, ctx, receive(t, ctx, transfer)); err != nil { t.Fatal(err) }
	if err := socket.Close(); err != nil { t.Fatal(err) }
	close(release)
	expect("receiver:2:2", "act:2:2", "mark:1:3", "act:1:4", "error:1", "touch", "act:1:5", "disconnect:1")
}
`
