package partition_test

import (
	"context"
	"net"
	"slices"
	"testing"

	client "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/client"
	game "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	c "github.com/demiurgos-hub/golem-engine/golem-go-client"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

const (
	leaderID    = 101
	followerID  = 102
	neighbourID = 201
)

type followerView struct {
	x                float32
	steps, secret    uint32
	compact, removed bool
}

type splitObserver struct {
	*client.EntityManager
	events  chan string
	views   chan followerView
	compact bool
}

// ApplyCompactUpdate marks callbacks reached through real datagram delivery.
func (o *splitObserver) ApplyCompactUpdate(frame []byte) {
	o.compact = true
	defer func() { o.compact = false }()
	o.EntityManager.ApplyCompactUpdate(frame)
}

// ApplyRaw records opaque event markers without adding a public event schema.
func (o *splitObserver) ApplyRaw(b []byte) { o.events <- string(b) }

func (o *splitObserver) expect(t *testing.T, ctx context.Context, events ...string) {
	t.Helper()
	for _, want := range events {
		if got := receive(t, ctx, o.events); got != want {
			t.Fatalf("received event %q, want %q", got, want)
		}
	}
}

func (o *splitObserver) follower(t *testing.T, ctx context.Context, x float32, steps, secret uint32) bool {
	t.Helper()
	for {
		v := receive(t, ctx, o.views)
		if v.removed || v.secret != secret || v.steps > steps {
			t.Fatalf("unexpected follower view %+v, want x=%g steps=%d secret=%d", v, x, steps, secret)
		}
		if v.steps == steps && v.x == x {
			return v.compact
		}
	}
}

func connectObserver(t *testing.T, ctx context.Context, opts c.ConnectOptions) (*c.GameClient, *splitObserver) {
	t.Helper()
	o := &splitObserver{EntityManager: client.NewEntityManager(), events: make(chan string, 32), views: make(chan followerView, 64)}
	update := func(e client.SyncedEntity) {
		if e.EntityID() == followerID {
			f := e.(*client.SyncedWalker)
			o.views <- followerView{x: f.PosX(), steps: f.Steps(), secret: f.Secret(), compact: o.compact}
		}
	}
	o.OnSpawn(update)
	o.OnUpdate(update)
	o.OnRemove(func(id int64) {
		if id == followerID {
			o.views <- followerView{removed: true}
		}
	})
	gc := c.NewGameClient(c.GameClientOptions{
		EntityManager: o, EventManager: o,
		DecodeEntity: func(b []byte) (any, error) { msg := new(client.EntityUpdate); return msg, msg.Unmarshal(b) },
		EncodeCommand: func(cmd any) ([]byte, error) {
			if raw, ok := cmd.([]byte); ok {
				return raw, nil
			}
			return cmd.(*client.ClientMessage).Marshal(), nil
		},
		EncodePacket: func(frames [][]byte) ([]byte, error) { return (&client.ClientPacket{Frames: frames}).Marshal(), nil },
	})
	check(t, gc.Connect(ctx, opts))
	t.Cleanup(gc.Disconnect)
	return gc, o
}

func splitTransport(t *testing.T, kind c.TransportKind) (*golem.Server, c.ConnectOptions, golem.EventDelivery) {
	t.Helper()
	cfg := golem.ServerConfig{SendServerTicks: true}
	opts := c.ConnectOptions{Transport: kind}
	lane := golem.EventStream
	if kind == c.TransportWebSocket {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		check(t, err)
		cfg.Addr = ln.Addr().String()
		check(t, ln.Close())
		cfg.Transport, cfg.StateUpdateLane = golem.TransportWebSocket, golem.StateUpdateLaneStream
		opts.URL = "ws://" + cfg.Addr + "/ws"
	} else {
		ln, err := net.ListenPacket("udp", "127.0.0.1:0")
		check(t, err)
		cfg.Addr = ln.LocalAddr().String()
		check(t, ln.Close())
		cfg.Transport, cfg.StateUpdateLane = golem.TransportWebTransport, golem.StateUpdateLaneDatagram
		cfg.DevSelfSignedCert = true
		opts.URL = "https://" + cfg.Addr + "/wt"
		lane = golem.EventReliableOrdered
	}
	return newRegions(t, cfg), opts, lane
}

// The left player's follower belongs to the player on the right. A third
// session outside both fields of interest receives only the parent markers.
func TestGeneratedClientsAtSplit(t *testing.T) {
	for _, kind := range []c.TransportKind{c.TransportWebSocket, c.TransportWebTransport} {
		t.Run(string(kind), func(t *testing.T) { exerciseClients(t, kind, false) })
		t.Run(string(kind)+"/grant-at-arrival", func(t *testing.T) { exerciseClients(t, kind, true) })
	}
}

func exerciseClients(t *testing.T, kind c.TransportKind, grantAtArrival bool) {
	s, opts, lane := splitTransport(t, kind)
	workers := s.Workers()
	left, right := workers[0], workers[1]
	connected := make(chan int64, 3)
	type walk struct {
		sender, id int64
		worker     golem.WorkerID
	}
	commands := make(chan walk, 16)
	notify := func(w *golem.Worker, id int64, marker string) {
		for _, sid := range w.SessionsKnowing(id) {
			if err := w.SendServerEvent(sid, lane, []byte(marker)); err != nil {
				t.Error(err)
			}
		}
	}
	for i, w := range workers {
		rt := game.NewWorkerRuntime(w)
		rt.Commands.BindAllHandlers(func(_ *golem.Session, err error) { t.Error(err) })
		rt.WorkerCommands.OnAwardSteps(func(golem.WorkerID, golem.Entity, game.AwardStepsWorkerCommand) {
			t.Error("client invoked Worker command")
		})
		w.OnConnect(func(sess *golem.Session) {
			x := []float32{-2, 2, 70}[i]
			id := []int64{leaderID, neighbourID, 301}[i]
			if err := w.SpawnAvatar(sess, game.NewSyncedWalker(x, 0, 0, 0, id), golem.AvatarOptions{FOIRadius: 8}); err != nil {
				t.Error(err)
			}
			connected <- sess.ID
		})
		w.OnTransferSuspend(func(e golem.Entity, _ golem.WorkerID) {
			if e.EntityID() == leaderID {
				notify(w, followerID, "depart")
			}
		})
		w.OnArrival(func(e golem.Entity, _ golem.WorkerID) {
			if e.EntityID() == leaderID {
				if grantAtArrival && w == left {
					owner, owned := w.Owner(leaderID)
					if !owned || !w.SetOwner(followerID, owner) {
						t.Error("ownership change on arrival failed")
					}
				}
				notify(w, followerID, "arrive")
			}
		})
		rt.Commands.OnWalk(func(sender int64, e *game.SyncedWalker, cmd *game.WalkCommand) {
			if e.Server() != w.Server || w.AuthorityGeneration(e.EntityID()) == 0 {
				t.Error("command ran without authority")
			}
			e.SetSteps(e.Steps() + 1)
			if e.EntityID() == leaderID {
				notify(w, followerID, "walk")
			}
			commands <- walk{sender, e.EntityID(), w.ID()}
		})
	}
	ctx := startGame(t, s)
	for _, hash := range s.WebTransportCertificateHashes() {
		opts.ServerCertificateHashes = append(opts.ServerCertificateHashes, c.CertificateHash(hash))
	}
	a, first := connectObserver(t, ctx, opts)
	sidA := receive(t, ctx, connected)
	b, second := connectObserver(t, ctx, opts)
	sidB := receive(t, ctx, connected)
	_, distant := connectObserver(t, ctx, opts)
	receive(t, ctx, connected)
	onWorker(t, ctx, left, func() {
		if err := left.CreateEntity(game.NewSyncedWalker(-1, 0, 0, 77, followerID), sidB); err != nil {
			t.Error(err)
		}
		if err := left.SetAuthorityGroup(leaderID, followerID); err != nil {
			t.Error(err)
		}
	})
	first.follower(t, ctx, -1, 0, 0)
	second.follower(t, ctx, -1, 0, 77)
	check(t, left.BroadcastServerEvent(lane, []byte("left")))
	check(t, right.BroadcastServerEvent(lane, []byte("right")))
	check(t, s.BroadcastServerEvent(lane, []byte("ready")))
	first.expect(t, ctx, "left", "ready")
	second.expect(t, ctx, "right", "ready")
	distant.expect(t, ctx, "ready")
	expectWalk := func(want walk) {
		t.Helper()
		if got := receive(t, ctx, commands); got != want {
			t.Fatalf("command %+v, want %+v", got, want)
		}
	}

	// Field 2 is not a player command. A forged envelope and an unowned
	// target must both be ignored before the following ordered inputs.
	check(t, b.SendOrdered([]byte{0x12, 4, 0x08, followerID, 0x10, 7}))
	check(t, client.SendWalkOrdered(b, leaderID, 1))
	check(t, client.SendWalkOrdered(b, followerID, 1))
	check(t, client.SendWalkOrdered(b, neighbourID, 1))
	expectWalk(walk{sidB, followerID, left.ID()})
	expectWalk(walk{sidB, neighbourID, right.ID()})
	compact := first.follower(t, ctx, -1, 1, 0)
	if compact != (kind == c.TransportWebTransport) {
		t.Fatalf("local compact delta: %v", compact)
	}
	second.follower(t, ctx, -1, 1, 77)
	onWorker(t, ctx, left, func() {
		e, _ := left.Get(followerID)
		e.(*game.SyncedWalker).SetSecret(88)
	})
	second.follower(t, ctx, -1, 1, 88)

	steps := uint32(1)
	for _, move := range []struct {
		from, to *golem.Worker
		x        float32
	}{{left, right, 1}, {right, left, -2}} {
		check(t, teleport(t, ctx, move.from, leaderID, golem.TeleportTarget{Position: p.Vec3{X: move.x}}))
		check(t, client.SendWalkOrdered(a, leaderID, 1))
		expectWalk(walk{sidA, leaderID, move.to.ID()})
		first.expect(t, ctx, "depart", "arrive", "walk")
		second.expect(t, ctx, "depart", "arrive", "walk")
		if grantAtArrival && move.to == left {
			break
		}
		first.follower(t, ctx, move.x+1, steps, 0)
		second.follower(t, ctx, move.x+1, steps, 88)
		check(t, client.SendWalkOrdered(b, followerID, 1))
		expectWalk(walk{sidB, followerID, move.to.ID()})
		steps++
		first.follower(t, ctx, move.x+1, steps, 0)
		second.follower(t, ctx, move.x+1, steps, 88)
	}
	if !grantAtArrival {
		onWorker(t, ctx, left, func() {
			if !left.SetOwner(followerID, sidA) {
				t.Error("ownership change failed")
			}
		})
	}
	// A previously queued view may precede the grant or revocation. Require
	// both refreshes before issuing another command that could mask a lost one.
	for _, viewer := range []struct {
		observer *splitObserver
		secret   uint32
	}{{first, 88}, {second, 0}} {
		for {
			v := receive(t, ctx, viewer.observer.views)
			if v.removed || v.steps != steps || v.x != -1 || (v.secret != 0 && v.secret != 88) {
				t.Fatalf("unexpected follower state at ownership change: %+v", v)
			}
			if v.secret == viewer.secret {
				break
			}
		}
	}
	check(t, client.SendWalkOrdered(b, followerID, 1))
	check(t, client.SendWalkOrdered(b, neighbourID, 1))
	expectWalk(walk{sidB, neighbourID, right.ID()})
	check(t, client.SendWalk(a, followerID, 1))
	expectWalk(walk{sidA, followerID, left.ID()})
	first.follower(t, ctx, -1, steps+1, 88)
	second.follower(t, ctx, -1, steps+1, 0)

	onWorker(t, ctx, left, func() {
		left.JoinVisibilityGroup(sidA, "team")
		left.SetEntityVisibilityGroup(followerID, "team")
	})
	if v := receive(t, ctx, second.views); !v.removed {
		t.Fatalf("expected visibility exit, got %+v", v)
	}
	if got := s.SessionsKnowing(followerID); !slices.Equal(got, []int64{sidA}) {
		t.Fatalf("restricted audience %v", got)
	}
	notify(right, followerID, "team")
	check(t, s.BroadcastServerEvent(lane, []byte("end")))
	first.expect(t, ctx, "team", "end")
	second.expect(t, ctx, "end")
	distant.expect(t, ctx, "end")
	if len(distant.views) != 0 {
		t.Error("distant client saw follower")
	}
	for _, gc := range []*c.GameClient{a, b} {
		if tick, ok := gc.ServerTick(); !ok || tick == 0 || gc.ServerTickRate() != 50 {
			t.Errorf("client tick %d at %d Hz", tick, gc.ServerTickRate())
		}
	}
	a.Disconnect()
	waitOnWorker(t, ctx, left, func() bool { return len(s.SessionsKnowing(followerID)) == 0 })
}
