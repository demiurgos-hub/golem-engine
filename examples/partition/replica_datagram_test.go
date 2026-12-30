package partition_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	client "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/client"
	game "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	c "github.com/demiurgos-hub/golem-engine/golem-go-client"
	"github.com/demiurgos-hub/golem-engine/golem-go-client/pb"
)

type walkerDelivery struct {
	id             int64
	revision, mask uint64
	steps, secret  uint32
}

// Observe the real generated manager's callbacks and the mask on its input.
// All manager calls run on one client dispatcher.
type walkerView struct {
	*client.EntityManager
	mask       uint64
	deliveries chan walkerDelivery
}

// ApplyCompactUpdate records the incoming mask for the generated callback.
func (v *walkerView) ApplyCompactUpdate(record []byte) {
	r := pb.NewReader(record)
	r.Int64()
	r.Uint64()
	v.mask = r.Uint64()
	v.EntityManager.ApplyCompactUpdate(record)
	v.mask = 0
}

func connectWalkerView(t *testing.T, ctx context.Context, opts c.ConnectOptions) *walkerView {
	v, _ := connectWalkerChannel(t, ctx, opts, nil)
	return v
}

func connectWalkerChannel(t *testing.T, ctx context.Context, opts c.ConnectOptions, factory c.ChannelFactory) (*walkerView, *c.GameClient) {
	t.Helper()
	v := &walkerView{EntityManager: client.NewEntityManager(), deliveries: make(chan walkerDelivery, 1024)}
	capture := func(e client.SyncedEntity) {
		w := e.(*client.SyncedWalker)
		v.deliveries <- walkerDelivery{w.EntityID(), w.Revision(), v.mask, w.Steps(), w.Secret()}
	}
	v.OnSpawn(capture)
	v.OnUpdate(capture)
	conn := c.NewGameClient(c.GameClientOptions{CreateChannel: factory, EntityManager: v, DecodeEntity: func(b []byte) (any, error) {
		msg := new(client.EntityUpdate)
		return msg, msg.Unmarshal(b)
	}})
	if err := conn.Connect(ctx, opts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Disconnect)
	return v, conn
}

// Hold the ordered reader before dispatch, leaving the real datagram reader,
// protocol and generated manager running independently.
type delayedWalkerStream struct {
	c.ReliableMessageChannel
	ctx      context.Context
	hold     chan chan struct{}
	held     chan struct{}
	reorder  atomic.Bool
	deferred chan func()
}

// OnEventualStateMessage can retain one record for out-of-order dispatch
// while the transport acknowledges both packets in its normal receive window.
func (d *delayedWalkerStream) OnEventualStateMessage(apply func([]byte)) {
	d.ReliableMessageChannel.OnEventualStateMessage(func(batch []byte) {
		if d.reorder.Swap(false) {
			owned := append([]byte(nil), batch...)
			d.deferred <- func() { apply(owned) }
			return
		}
		apply(batch)
	})
}

func (d *delayedWalkerStream) OnMessage(apply func([]byte)) {
	d.ReliableMessageChannel.OnMessage(func(frame []byte) {
		r := pb.NewReader(frame)
		field, _ := r.Tag()
		if field == 1 {
			select {
			case release := <-d.hold:
				d.held <- struct{}{}
				select {
				case <-release:
				case <-d.ctx.Done():
					return
				}
			default:
			}
		}
		apply(frame)
	})
}

func TestWalkerDelayedRefresh(t *testing.T) {
	for _, mode := range []string{"ordinary", "broadcast", "partitioned", "callback"} {
		t.Run(mode, func(t *testing.T) {
			pc, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := pc.LocalAddr().String()
			pc.Close()
			cfg := golem.ServerConfig{Addr: addr, DevSelfSignedCert: true, CellSize: 4, TickRate: 60, SendServerTicks: true}
			var root, src, dst *golem.Server
			if mode == "ordinary" || mode == "broadcast" {
				if mode == "broadcast" {
					cfg.CellSize = 0
				}
				root = golem.NewServer(cfg)
				game.NewRuntime(root)
				src, dst = root, root
			} else {
				root, err = golem.NewPartitionedServer(cfg, golem.PartitionConfig{
					Bounds: golem.Bounds{Min: golem.Point{X: -20, Y: -20}, Max: golem.Point{X: 20, Y: 20}},
					Sites:  []golem.Point{{X: -10}, {X: 10}}, WorkerFOI: 8,
					Connect: func(*golem.Session) golem.WorkerID { return 1 },
				})
				if err != nil {
					t.Fatal(err)
				}
				for _, w := range root.Workers() {
					game.NewWorkerRuntime(w)
				}
				src, dst = root.Workers()[0].Server, root.Workers()[1].Server
				if mode == "callback" {
					dst.OnUpdates(func([][]byte) {})
				}
			}
			actor := game.NewSyncedWalker(-1, 0, 0, 42, 1)
			probe := game.NewSyncedWalker(-1, 0, 0, 99, 2)
			for _, e := range []*game.SyncedWalker{actor, probe} {
				if err := src.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
			}
			connected := make(chan int64, 1)
			dst.OnConnect(func(s *golem.Session) {
				if cfg.CellSize > 0 {
					dst.AssignFOI(s.ID, 1, 6, 0)
				}
				connected <- s.ID
			})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			// A broadcast snapshot must follow the first spawn flush.
			flushed := make(chan struct{})
			src.OnTickEnd(func(tick uint64, _ time.Duration) {
				if tick == 1 {
					close(flushed)
				}
			})
			done := make(chan error, 1)
			go func() { done <- root.Run(ctx) }()
			t.Cleanup(func() {
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			})
			if err := root.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case <-flushed:
			case <-ctx.Done():
				t.Fatal("first flush did not complete")
			}
			d := &delayedWalkerStream{ctx: ctx, hold: make(chan chan struct{}, 1), held: make(chan struct{}, 1), deferred: make(chan func(), 1)}
			opts := c.ConnectOptions{Transport: c.TransportWebTransport, URL: "https://" + addr + "/wt", TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, EventualAckIntervalMs: 1000}
			v, conn := connectWalkerChannel(t, ctx, opts, func(ctx context.Context, opts c.ConnectOptions) (c.ReliableMessageChannel, error) {
				ch, err := c.DialChannel(ctx, opts)
				d.ReliableMessageChannel = ch
				return d, err
			})
			var moves atomic.Int32
			conn.OnSpaceChanged(func(c.SpaceID, c.SpaceID) { moves.Add(1) })
			var viewer int64
			select {
			case viewer = <-connected:
			case <-ctx.Done():
				t.Fatal("no session")
			}
			next := func() walkerDelivery {
				t.Helper()
				select {
				case got := <-v.deliveries:
					return got
				case <-ctx.Done():
					t.Fatal("no walker update")
				}
				return walkerDelivery{}
			}
			for range 2 {
				if got := next(); got.secret != 0 || got.mask != 0 {
					t.Fatal("bad spawn", got)
				}
			}
			post := func(fn func()) {
				t.Helper()
				if err := src.Post(func(*golem.Server) { fn() }); err != nil {
					t.Fatal(err)
				}
			}
			for i, owner := range []int64{viewer, 0} {
				release := make(chan struct{})
				d.hold <- release
				post(func() {
					if !src.SetOwner(1, owner) {
						t.Error("ownership change failed")
					}
				})
				select {
				case <-d.held:
				case <-ctx.Done():
					t.Fatal("refresh did not reach the reliable reader")
				}
				n := uint32(i + 1)
				post(func() {
					actor.SetSteps(n)
					if owner == 0 {
						actor.SetSecret(73)
					}
					probe.SetSteps(n)
				})
				if got := next(); got.id != 2 || got.mask != 4 || got.steps != n || got.secret != 0 {
					t.Fatalf("while the refresh was blocked, got %+v instead of just the unrelated compact", got)
				}
				close(release)
				wantSecret := uint32(0)
				if owner != 0 {
					wantSecret = 42
				}
				for _, steps := range []uint32{n - 1, n} {
					if got := next(); got.id != 1 || got.steps != steps || got.secret != wantSecret {
						t.Fatalf("after delayed ownership refresh got %+v, want steps=%d secret=%d", got, steps, wantSecret)
					}
				}
			}
			// Allow a change submitted before the second receipt to arrive
			// reliably, but require compact delivery to resume.
			for n := uint32(3); ; n++ {
				post(func() { actor.SetSteps(n) })
				got := next()
				if got.id != 1 || got.secret != 0 || got.steps != n || n > 30 {
					t.Fatalf("compact recovery failed: %+v", got)
				}
				if got.mask == 4 {
					break
				}
			}
			if _, ok := conn.ServerTick(); !ok || moves.Load() != 0 || conn.Space() != 0 {
				t.Fatal("receipt disturbed the wire clock or changed the visible space")
			}
			// A later position must include the unacknowledged steps, or
			// recover with a full refresh if the replica has only position.
			d.reorder.Store(true)
			post(func() { actor.SetSteps(100) })
			var deliverOlder func()
			select {
			case deliverOlder = <-d.deferred:
			case <-ctx.Done():
				t.Fatal("missing compact to reorder")
			}
			post(func() { actor.SetPosition(-2, 0) })
			newer := next()
			deliverOlder()
			if newer.id != 1 || newer.steps != 100 || newer.secret != 0 {
				t.Fatalf("newer position superseded missing steps: %+v", newer)
			}
			post(func() { probe.SetSteps(101) })
			if got := next(); got.id != 2 || got.steps != 101 {
				t.Fatalf("older compact regressed the generated manager: %+v", got)
			}
			if src == dst {
				return
			}

			// Pause the receiver while the source publishes a public change
			// followed by a private-only change. The coalesced full must keep
			// the former and redact the latter even under continued movement.
			wait := func(ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatal("timed out waiting for coalesced replica")
				}
			}
			paused, resume, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			d.hold <- release
			if err := dst.Post(func(*golem.Server) {
				close(paused)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}); err != nil {
				t.Fatal(err)
			}
			wait(paused)
			// Post runs at most once per drain for each of these callbacks.
			for _, change := range []func(){func() { actor.SetSteps(102) }, func() { actor.SetSecret(123) }, func() {}} {
				ran := make(chan struct{})
				post(func() { change(); close(ran) })
				wait(ran)
			}
			close(resume)
			wait(d.held)
			post(func() { actor.SetPosition(-3, 0); probe.SetSteps(103) })
			if got := next(); got.id != 2 || got.mask != 4 || got.steps != 103 {
				t.Fatalf("compact overtook coalesced refresh: %+v", got)
			}
			close(release)
			for range 2 {
				if got := next(); got.id != 1 || got.steps != 102 || got.secret != 0 {
					t.Fatalf("incorrect coalesced view: %+v", got)
				}
			}
		})
	}
}

// TestGeneratedWalkerReplicaDatagrams checks masks, redaction and revisions
// at both real clients, including the callback and mixed-transport paths.
func TestGeneratedWalkerReplicaDatagrams(t *testing.T) {
	for _, mode := range []string{"arena", "callback", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			pc, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := pc.LocalAddr().String()
			pc.Close()
			root, err := golem.NewPartitionedServer(golem.ServerConfig{Addr: addr, DevSelfSignedCert: true, CellSize: 4, TickRate: 60, StateUpdateLane: golem.StateUpdateLaneDatagram},
				golem.PartitionConfig{
					Bounds: golem.Bounds{Min: golem.Point{X: -20, Y: -20}, Max: golem.Point{X: 20, Y: 20}},
					Sites:  []golem.Point{{X: -10}, {X: 10}}, WorkerFOI: 8,
					Connect: func(*golem.Session) golem.WorkerID { return 1 },
				})
			if err != nil {
				t.Fatal(err)
			}
			src, dst := root.Workers()[0], root.Workers()[1]
			game.NewWorkerRuntime(src)
			game.NewWorkerRuntime(dst)
			if mode == "callback" {
				dst.OnUpdates(func([][]byte) {})
			}
			const population = 300
			actors := make([]*game.SyncedWalker, population)
			for i := range actors {
				actors[i] = game.NewSyncedWalker(-1, 0, 0, 42, int64(i+1))
				if err := src.CreateEntity(actors[i]); err != nil {
					t.Fatal(err)
				}
			}
			connected := make(chan int64, 2)
			dst.OnConnect(func(s *golem.Session) {
				if err := dst.AssignFOI(s.ID, 1, 6, 0); err != nil {
					t.Error(err)
				}
				connected <- s.ID
			})
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			done := make(chan error, 1)
			go func() { done <- root.Run(ctx) }()
			t.Cleanup(func() {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			})
			if err := root.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}
			wt := c.ConnectOptions{Transport: c.TransportWebTransport, URL: "https://" + addr + "/wt", TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
			second := wt
			if mode == "mixed" {
				ws := httptest.NewServer(root.WebSocketHandler())
				t.Cleanup(ws.Close)
				second = c.ConnectOptions{Transport: c.TransportWebSocket, URL: "ws" + ws.URL[4:] + "/ws"}
			}
			connect := func(opts c.ConnectOptions) (*walkerView, int64) {
				t.Helper()
				v := connectWalkerView(t, ctx, opts)
				select {
				case sid := <-connected:
					return v, sid
				case <-ctx.Done():
					t.Fatal("no session")
				}
				return nil, 0
			}
			owner, a := connect(wt)
			other, b := connect(second)
			next := func(v *walkerView) walkerDelivery {
				t.Helper()
				select {
				case got := <-v.deliveries:
					return got
				case <-ctx.Done():
					t.Fatal("no replica delivery")
				}
				return walkerDelivery{}
			}
			post := func(change func()) {
				t.Helper()
				if err := src.Post(func(*golem.Server) { change() }); err != nil {
					t.Fatal(err)
				}
			}
			const steps, secret uint64 = 1 << 2, 1 << 3
			expect := func(v *walkerView, rev, mask uint64, n, private uint32) {
				t.Helper()
				if mode == "mixed" && v == other {
					mask = 0
				}
				want := walkerDelivery{1, rev, mask, n, private}
				if got := next(v); got != want {
					t.Fatalf("got %+v, want %+v", got, want)
				}
			}
			for _, v := range []*walkerView{owner, other} {
				seen := map[int64]bool{}
				for range population {
					got := next(v)
					if got.id < 1 || got.id > population || seen[got.id] || got != (walkerDelivery{id: got.id}) {
						t.Fatalf("initial view %+v", got)
					}
					seen[got.id] = true
				}
			}
			main := actors[0]
			post(func() {
				if !src.SetOwner(1, a) {
					t.Error("grant failed")
				}
			})
			expect(owner, 1, 0, 0, 42)
			expect(other, 1, 0, 0, 0)
			post(func() { main.SetSecret(43) })
			expect(owner, 2, secret, 0, 43)
			post(func() { main.SetSteps(1); main.SetSecret(44) })
			expect(owner, 4, steps|secret, 1, 44)
			expect(other, 4, steps, 1, 0)
			post(func() {
				if !src.SetOwner(1, b) {
					t.Error("transfer failed")
				}
			})
			expect(owner, 5, 0, 1, 0)
			expect(other, 5, 0, 1, 44)
			post(func() { main.SetSecret(45) })
			expect(other, 6, secret, 1, 45)

			// Force several payloads while both views share the same public mask.
			post(func() {
				for _, e := range actors {
					e.SetSteps(2)
				}
			})
			for _, v := range []*walkerView{owner, other} {
				seen := map[int64]bool{}
				for range population {
					got := next(v)
					want := walkerDelivery{id: got.id, revision: 1, mask: steps, steps: 2}
					if got.id == 1 {
						want.revision = 7
						if v == other {
							want.secret = 45
						}
					}
					if mode == "mixed" && v == other {
						want.mask = 0
					}
					if got.id < 1 || got.id > population || seen[got.id] || got != want {
						t.Fatalf("crowd got %+v, want %+v", got, want)
					}
					seen[got.id] = true
				}
			}
		})
	}
}
