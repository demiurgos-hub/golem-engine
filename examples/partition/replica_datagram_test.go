package partition_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http/httptest"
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
	t.Helper()
	v := &walkerView{EntityManager: client.NewEntityManager(), deliveries: make(chan walkerDelivery, 1024)}
	capture := func(e client.SyncedEntity) {
		w := e.(*client.SyncedWalker)
		v.deliveries <- walkerDelivery{w.EntityID(), w.Revision(), v.mask, w.Steps(), w.Secret()}
	}
	v.OnSpawn(capture)
	v.OnUpdate(capture)
	conn := c.NewGameClient(c.GameClientOptions{EntityManager: v, DecodeEntity: func(b []byte) (any, error) {
		msg := new(client.EntityUpdate)
		return msg, msg.Unmarshal(b)
	}})
	if err := conn.Connect(ctx, opts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Disconnect)
	return v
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
