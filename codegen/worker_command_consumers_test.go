package codegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerCommandGeneratedConsumers(t *testing.T) {
	dir := t.TempDir()
	writeGoConsumerModule(t, dir, "workerconsumer")
	for _, name := range []string{"private", "shared"} {
		project := filepath.Join(dir, name)
		config := workerProject
		if name == "shared" {
			config += "  go-client: {out: out/client, package: client}\n"
		}
		workerProjectInputs(t, project, config)
		workerOneWayInputs(t, project)
		// Exercise both standalone clone helpers and partial overlap with
		// snapshot_reuse (only Leaf already has a clone in entities_pb.go).
		sentinel := "entity: Sentinel\nvars: {leaf: {tag: 1, type: Leaf, sync: tick}}\n"
		if name == "shared" {
			sentinel += "snapshot_reuse: true\n"
			writeConsumerFile(t, project, "schemas/commands/walk.yaml", "command: Walk\nfields: {}\n")
		}
		writeConsumerFile(t, project, "schemas/entities/sentinel.yaml", sentinel)
		if err := Bake(project); err != nil {
			t.Fatal(err)
		}
		writeConsumerFile(t, project, "out/server/worker_test.go", strings.ReplaceAll(goWorkerOneWayContract, "PROJECT", name))
	}
	writeConsumerFile(t, dir, "shared/out/server/client_test.go", goWorkerIsolationContract)
	testWorkerConsumer(t, dir)
}

func testWorkerConsumer(t *testing.T, dir string) {
	t.Helper()
	runConsumer(t, dir, "go", "mod", "tidy")
	runConsumer(t, dir, "go", "vet", "./...")
	args := []string{"test", "-count=1"}
	if os.Getenv("GOLEM_CONSUMER_RACE") == "1" {
		args = append(args, "-race")
	}
	runConsumer(t, dir, "go", append(args, "./...")...)
}

const goWorkerOneWayContract = `package generated_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
	. "workerconsumer/PROJECT/out/server"
)

type wrapper struct {
	*SyncedPlayer
	getters int
}

func (e *wrapper) GetSyncedPlayer() *SyncedPlayer {
	e.getters++
	return e.SyncedPlayer
}

func TestDelivery(t *testing.T) {
	t.Run("ordinary", func(t *testing.T) {
		s, rt := NewServer(golem.ServerConfig{TickRate: 120})
		exercise(t, s, rt, rt)
	})
	t.Run("nonNeighbours", func(t *testing.T) {
		s, err := golem.NewPartitionedServer(golem.ServerConfig{CellSize: 8, TickRate: 120}, golem.PartitionConfig{
			Bounds: golem.Bounds{Min: golem.Point{X:-150, Y:-50}, Max: golem.Point{X:150,Y:50}},
			Sites: []golem.Point{{X:-100}, {}, {X:100}}, WorkerFOI: 15,
		})
		if err != nil { t.Fatal(err) }
		runtimes := []*Runtime{}
		for _, w := range s.Workers() {
			runtimes = append(runtimes, NewWorkerRuntime(w))
		}
		exercise(t, s, runtimes[2], runtimes[0])
	})
}

func payload() ApplyDamageWorkerCommand {
	return ApplyDamageWorkerCommand{
		AttackerID: 34, Amount: 50, From: 99, Raw: []byte{1},
		Bag: Bag{
			Sample: Leaf{Raw: []byte{2}},
			Items: []Leaf{{Raw: []byte{3}, Chunks: [][]byte{nil, {}, {4}}, Scores: []int64{5}}},
		},
	}
}

func exercise(t *testing.T, s *golem.Server, src, dst *Runtime) {
	e := &wrapper{SyncedPlayer: NewSyncedPlayer(-100, 0)}
	wrong := NewSyncedSentinel(-100, 0, Leaf{})
	if err := dst.Server.CreateEntity(e); err != nil { t.Fatal(err) }
	if err := dst.Server.CreateEntity(wrong); err != nil { t.Fatal(err) }
	id, fromID, toID := e.EntityID(), src.Server.Worker().ID(), dst.Server.Worker().ID()
	sender, receiver := src.WorkerCommands, dst.WorkerCommands
	if src != dst {
		sender.OnSpawnPatrol(func(golem.WorkerID, SpawnPatrolWorkerCommand) { t.Error("sender handled remote command") })
	}
	receiver.OnSpawnPatrol(func(golem.WorkerID, SpawnPatrolWorkerCommand) {})
	receiver.OnSpawnPatrol(nil)
	if err := sender.SendSpawnPatrol(toID, SpawnPatrolWorkerCommand{}); !errors.Is(err, golem.ErrWorkerCommandHandler) {
		t.Fatalf("worker unregister: %v", err)
	}
	receiver.OnSetDestination(func(golem.WorkerID, *SyncedPlayer, SetDestinationWorkerCommand) {})
	receiver.OnSetDestination(nil)
	if err := sender.SendSetDestination(id, SetDestinationWorkerCommand{}); !errors.Is(err, golem.ErrWorkerCommandHandler) {
		t.Fatalf("typed unregister: %v", err)
	}
	var damage, movement, patrol int
	receiver.OnApplyDamage(func(from golem.WorkerID, target golem.Entity, cmd ApplyDamageWorkerCommand) {
		if from != fromID || target != e || !reflect.DeepEqual(cmd, payload()) {
			t.Errorf("bad command from %d: %+v", from, cmd)
		}
		cmd.Bag.Items[0].Chunks[2][0] = 77
		damage++
	})
	receiver.OnSetDestination(func(from golem.WorkerID, target *SyncedPlayer, cmd SetDestinationWorkerCommand) {
		if from != fromID || target != e.SyncedPlayer || cmd.X != 42 || damage != 2 {
			t.Error("typed target or FIFO")
		}
		movement++
	})
	receiver.OnSpawnPatrol(func(from golem.WorkerID, cmd SpawnPatrolWorkerCommand) {
		if from != fromID || cmd.Count != 3 { t.Error("worker command") }
		patrol++
	})
	if err := sender.SendSetDestination(wrong.EntityID(), SetDestinationWorkerCommand{}); !errors.Is(err, golem.ErrWorkerCommandType) {
		t.Fatalf("incompatible target: %v", err)
	}
	cmd := payload()
	for range 2 {
		if err := sender.SendApplyDamage(id, cmd); err != nil { t.Fatal(err) }
	}
	cmd.Raw[0], cmd.Bag.Sample.Raw[0], cmd.Bag.Items[0].Raw[0] = 10, 20, 30
	cmd.Bag.Items[0].Chunks[2][0], cmd.Bag.Items[0].Scores[0] = 40, 50
	cmd.Bag.Items[0].Chunks[0] = []byte{60}
	cmd.Bag.Items[0] = Leaf{}
	if err := sender.SendSetDestination(id, SetDestinationWorkerCommand{X:42}); err != nil { t.Fatal(err) }
	if err := sender.SendSpawnPatrol(toID, SpawnPatrolWorkerCommand{Count:3}); err != nil { t.Fatal(err) }
	if e.getters != 0 || damage+movement+patrol != 0 { t.Fatal("gameplay during admission") }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dst.Server.OnTick(func(float64, *golem.Server) { cancel() })
	if err := s.Run(ctx); !errors.Is(err, context.Canceled) { t.Fatal(err) }
	if damage != 2 || movement != 1 || patrol != 1 || e.getters != 1 {
		t.Fatalf("damage %d movement %d patrol %d getters %d", damage, movement, patrol, e.getters)
	}
	if stats := s.WorkerMessagingStats(); stats.Accepted != 4 || stats.Executed != 4 || stats.PendingReplies != 0 {
		t.Fatalf("unexpected tracking or delivery: %+v", stats)
	}
}
`

const goWorkerIsolationContract = `package generated

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/pb"
	golemclient "github.com/demiurgos-hub/golem-engine/golem-go-client"
	"workerconsumer/shared/out/client"
)

func TestPlayerCannotDispatchWorkerCommand(t *testing.T) {
	s, rt := NewServer(golem.ServerConfig{TickRate:120, Transport:golem.TransportWebSocket, StateUpdateLane:golem.StateUpdateLaneStream})
	rt.WorkerCommands.OnSpawnPatrol(func(golem.WorkerID, SpawnPatrolWorkerCommand) {
		t.Error("client invoked worker handler")
	})
	walks := 0
	rt.Commands.OnWalk(func(int64, *WalkCommand) { walks++ })
	rt.Commands.BindStreamHandler(func(_ *golem.Session, err error) { t.Error(err) })
	walk := client.BuildWalkCommand().Marshal()
	httpServer := httptest.NewServer(s.WebSocketHandler())
	defer httpServer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := golemclient.DialWebSocket(ctx, golemclient.ConnectOptions{URL:"ws"+httpServer.URL[4:]})
	if err != nil { t.Fatal(err) }
	defer conn.Close()
	conn.OnMessage(func([]byte){})
	var packet client.ClientPacket
	for _, tag := range []int{2, 3, 4, 101, 100000} {
		frame := pb.AppendFramedMessage(nil, tag, []byte{8, 3})
		var message ClientMessage
		if err := message.Unmarshal(frame); err != nil || message.Payload != nil {
			t.Fatalf("invented tag %d reached the protocol: %v, %v", tag, message.Payload, err)
		}
		packet.Frames = append(packet.Frames, frame, walk, frame)
	}
	if err := conn.Send(packet.Marshal()); err != nil { t.Fatal(err) }
	s.OnTick(func(float64, *golem.Server) { if walks >= 5 { cancel() } })
	if err := s.Run(ctx); !errors.Is(err, context.Canceled) { t.Fatal(err) }
	if walks != 5 || s.WorkerMessagingStats().Executed != 0 {
		t.Fatalf("walks %d messaging %+v", walks, s.WorkerMessagingStats())
	}
}
`
