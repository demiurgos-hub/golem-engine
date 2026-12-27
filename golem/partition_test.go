package golem

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"slices"
	"testing"
	"time"

	client "github.com/demiurgos-hub/golem-engine/golem-go-client"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func threeRegions() PartitionConfig {
	return PartitionConfig{Bounds: Bounds{Point{-150, -50}, Point{150, 50}}, Sites: []Point{{-100, 0}, {0, 0}, {100, 0}}, WorkerFOI: 15}
}

func TestPartitionGeometry(t *testing.T) {
	c := threeRegions()
	s, err := NewPartitionedServer(ServerConfig{CellSize: 10}, c)
	if err != nil {
		t.Fatal(err)
	}
	c.Sites[0] = Point{}
	part := s.Partitioner()
	for _, tc := range []struct {
		x  float64
		id WorkerID
	}{{-150, 0}, {-50, 0}, {-49.99, 1}, {50, 1}, {100, 2}} {
		if id, ok := part.Locate(Point{tc.x, 0}); !ok || id != tc.id {
			t.Errorf("%v gives %d", tc, id)
		}
	}
	if part.sees(0, Point{-34, 0}) || !part.sees(0, Point{-35, 0}) {
		t.Error("wrong border distance")
	}
	if !slices.Equal(s.Workers()[1].Region().Neighbours, []WorkerID{0, 2}) {
		t.Fatal("neighbours")
	}
	if _, err := newPartitioner(c); err == nil {
		t.Fatal("duplicate site")
	}
	c = threeRegions()
	c.Sites[1].Y = math.NaN()
	if _, err := newPartitioner(c); err == nil {
		t.Fatal("NaN site")
	}
	if err := s.Workers()[0].AssignFOI(1, 1, 15, 1); err == nil {
		t.Fatal("oversized FOI")
	}
	if err := s.CreateEntity(&e2eEntity{id: 5}); !errors.Is(err, ErrPartitioned) {
		t.Fatal(err)
	}
	if _, err := s.Workers()[0].CaptureSnapshot(""); !errors.Is(err, ErrPartitioned) {
		t.Fatal(err)
	}
}

type walkingEntity struct {
	*e2eEntity
	private                 int
	srv                     *Server
	spawned, removed, ticks int
}

func (e *walkingEntity) BindServer(s *Server)     { e.srv = s }
func (e *walkingEntity) OnSpawn()                 { e.spawned++ }
func (e *walkingEntity) OnRemove()                { e.removed++ }
func (e *walkingEntity) Tick(float64)             { e.ticks++ }
func (e *walkingEntity) SetPosition(x, y float32) { e.x = float64(x); e.bump() }
func person(id int64, x float64) *walkingEntity {
	return &walkingEntity{e2eEntity: &e2eEntity{id: id, x: x, rev: 1}, private: 777}
}

func driveWorker(t *testing.T, w *Worker) {
	t.Helper()
	for len(w.transfers) > 0 {
		w.pending[<-w.transfers] = true
	}
	w.acceptPending()
	if err := w.step(.05, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
}
func TestPartitionCrossings(t *testing.T) {
	srv, err := NewPartitionedServer(ServerConfig{CellSize: 8}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	workers := srv.Workers()
	a, b, c := workers[0], workers[1], workers[2]
	for _, w := range workers {
		w.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) { return []byte(fmt.Sprintf("removed:%d:%d", id, rev)), nil })
	}
	e := person(1, -51)
	if err := a.CreateEntity(e, 91); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateEntity(person(1, 110)); err == nil {
		t.Fatal("duplicate ID")
	}
	driveWorker(t, a)
	driveWorker(t, b)
	driveWorker(t, c)
	if _, ok := c.Replica(1); ok {
		t.Fatal("far replica")
	}
	r, ok := b.Replica(1)
	if !ok || r.Authority != 0 || b.Len() != 0 || e.ticks != 1 {
		t.Fatal("invalid replica")
	}
	if _, ok := b.OwnedEntity(1, 91); ok {
		t.Fatal("commands on replica")
	}
	old := b.replicas[1].sample
	received := 0
	if err := SendRequest(b, 1, 5, func(w *Worker, entity Entity, v int) {
		if w != a || entity != e {
			t.Error("wrong request owner")
		}
		received += v
	}); err != nil {
		t.Fatal(err)
	}
	e.SetPosition(-49, 0)
	driveWorker(t, a)
	driveWorker(t, b)
	if received != 5 || e.srv != b.Server || b.AuthorityGeneration(1) == 0 || a.AuthorityGeneration(1) != 0 || e.ticks != 3 {
		t.Fatal("handoff", received, e.ticks)
	}
	if _, ok := a.Replica(1); !ok {
		t.Fatal("source lost view")
	}
	if err := SendRequest(b, 1, 7, func(w *Worker, entity Entity, v int) {
		if w != c || entity != e {
			t.Error("did not follow")
		}
		received += v
	}); err != nil {
		t.Fatal(err)
	}
	far := b.Teleport(1, TeleportTarget{Position: p.Vec3{X: 110}})
	driveWorker(t, c)
	if err := <-far; err != nil {
		t.Fatal(err)
	}
	driveWorker(t, b)
	driveWorker(t, c)
	if received != 12 || e.srv != c.Server || e.x != 110 || c.Len() != 1 || e.private != 777 || e.spawned != 1 || e.removed != 0 {
		t.Fatal("identity or request lost", received)
	}
	a.AdmitTransfer(func(int64, Point) error { return p.ErrBusy })
	refused := c.Teleport(1, TeleportTarget{Position: p.Vec3{X: -120}})
	driveWorker(t, a)
	if !errors.Is(<-refused, p.ErrBusy) || e.x != 110 || e.srv != c.Server {
		t.Fatal("invalid rollback")
	}
	a.AdmitTransfer(nil)
	back := c.Teleport(1, TeleportTarget{Position: p.Vec3{X: -120}})
	driveWorker(t, a)
	if err := <-back; err != nil {
		t.Fatal(err)
	}
	b.inbox.offer(update{1, old.Generation, 999, old})
	driveWorker(t, b)
	if _, ok := b.Replica(1); ok {
		t.Error("stale ghost")
	}
	if o, ok := a.Owner(1); !ok || o != 91 {
		t.Error("owner lost")
	}
	a.DeleteEntity(1)
	if e.removed != 1 {
		t.Error("missing removal")
	}
}

func TestPartitionRealClients(t *testing.T) {
	for _, wt := range []bool{false, true} {
		t.Run(fmt.Sprintf("webtransport=%t", wt), func(t *testing.T) {
			cfg := ServerConfig{TickRate: 50, CellSize: 5, DevSelfSignedCert: true, SendServerTicks: true}
			opts := client.ConnectOptions{}
			if wt {
				pc, err := net.ListenPacket("udp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				cfg.Addr = pc.LocalAddr().String()
				pc.Close()
				opts = client.ConnectOptions{Transport: client.TransportWebTransport, URL: "https://" + cfg.Addr + "/wt", TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
			} else {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				cfg.Addr = ln.Addr().String()
				ln.Close()
				cfg.Transport = TransportWebSocket
				cfg.StateUpdateLane = StateUpdateLaneStream
				opts = client.ConnectOptions{Transport: client.TransportWebSocket, URL: "ws://" + cfg.Addr + "/ws"}
			}
			srv, err := NewPartitionedServer(cfg, threeRegions())
			if err != nil {
				t.Fatal(err)
			}
			workers := srv.Workers()
			avatar := person(1, -100)
			received := make(chan WorkerID, 32)
			disconnected := make(chan WorkerID, 1)
			for _, w := range workers {
				w.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) { return []byte(fmt.Sprintf("removed:%d:%d", id, rev)), nil })
				command := func(sess *Session, data []byte) {
					if _, ok := w.OwnedEntity(1, sess.ID); !ok {
						t.Error("no local ownership")
					}
					received <- w.ID()
				}
				w.OnDisconnect(func(session *Session) { disconnected <- w.ID() })
				w.OnReliableUnordered(command)
				w.OnMessage(command)
			}
			if err := workers[0].CreateEntity(person(2, -99)); err != nil {
				t.Fatal(err)
			}
			workers[2].SetEntityVisibilityGroup(3, "team")
			if err := workers[2].CreateEntity(person(3, 101)); err != nil {
				t.Fatal(err)
			}
			workers[0].OnConnect(func(s *Session) {
				workers[0].JoinVisibilityGroup(s.ID, "team")
				if err := workers[0].SpawnAvatar(s, avatar, AvatarOptions{FOIRadius: 10, FOIMargin: 1}); err != nil {
					t.Error(err)
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			done := make(chan error, 1)
			go func() { done <- srv.Run(ctx) }()
			defer func() {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			}()
			if err := srv.WaitReady(ctx); err != nil {
				t.Fatal(err)
			}
			m := &e2eManager{vals: map[int64]int{}, last: map[int64]uint64{}, via: map[string]int{}}
			c := client.NewGameClient(client.GameClientOptions{EntityManager: m, EncodePacket: func(b [][]byte) ([]byte, error) { return b[0], nil }, EncodeCommand: func(any) ([]byte, error) { return []byte("move"), nil }, DecodeEntity: func(b []byte) (any, error) { return slices.Clone(b), nil }})
			if err := c.Connect(ctx, opts); err != nil {
				t.Fatal(err)
			}
			defer c.Disconnect()
			wait := func(near int64) {
				t.Helper()
				for {
					v, log, _ := m.snapshot()
					_, found := v[near]
					_, self := v[1]
					if slices.Contains(log, "remove:1") {
						t.Fatalf("avatar removed: %v", log)
					}
					if found && self && len(v) == 2 {
						return
					}
					select {
					case <-ctx.Done():
						t.Fatalf("missing view %v: %v %v", near, v, log)
					case <-time.After(5 * time.Millisecond):
					}
				}
			}
			wait(2)
			for _, i := range []int{0, 2, 0} {
				if err := c.Send("move"); err != nil {
					t.Fatal(err)
				}
				select {
				case owner := <-received:
					if owner != WorkerID(i) {
						t.Fatal(owner)
					}
				case <-ctx.Done():
					t.Fatal("missing input")
				}
				result := make(chan (<-chan error), 1)
				dest := float32(100)
				if i == 2 {
					dest = -100
				}
				if err := workers[i].Post(func(*Server) { result <- workers[i].Teleport(1, TeleportTarget{Position: p.Vec3{X: dest}}) }); err != nil {
					t.Fatal(err)
				}
				select {
				case ch := <-result:
					select {
					case err := <-ch:
						if err != nil {
							t.Fatal(err)
						}
					case <-ctx.Done():
						t.Fatal("transfer timeout")
					}
				case <-ctx.Done():
					t.Fatal("post timeout")
				}
				if dest > 0 {
					wait(3)
				} else {
					wait(2)
				}
			}
			c.Disconnect()
			select {
			case owner := <-disconnected:
				if owner != 2 {
					t.Fatalf("disconnect on Worker %d", owner)
				}
			case <-ctx.Done():
				t.Fatal("missing disconnect")
			}
		})
	}
}

func TestPartitionSafeInteriorAndReplicaDirectFlush(t *testing.T) {
	// Verify safeInterior never disagrees with Locate or sees on asymmetric,
	// 2-Worker, and 4-Worker layouts.
	layouts := []PartitionConfig{
		threeRegions(),
		{Bounds: Bounds{Point{0, 0}, Point{1024, 1024}}, Sites: []Point{{256, 512}, {768, 512}}, WorkerFOI: 32},
		{Bounds: Bounds{Point{0, 0}, Point{1024, 1024}}, Sites: []Point{{256, 256}, {768, 256}, {256, 768}, {768, 768}}, WorkerFOI: 32},
		{Bounds: Bounds{Point{-100, -100}, Point{100, 100}}, Sites: []Point{{-60, -40}, {50, -30}, {10, 60}}, WorkerFOI: 12},
	}
	for li, cfg := range layouts {
		p, err := newPartitioner(cfg)
		if err != nil {
			t.Fatalf("layout %d: %v", li, err)
		}
		for wid := WorkerID(0); int(wid) < len(cfg.Sites); wid++ {
			if !p.hasSafe[wid] {
				continue
			}
			b := p.safeInterior[wid]
			for ix := 0; ix <= 10; ix++ {
				for iy := 0; iy <= 10; iy++ {
					q := Point{
						X: b.Min.X + (b.Max.X-b.Min.X)*float64(ix)/10,
						Y: b.Min.Y + (b.Max.Y-b.Min.Y)*float64(iy)/10,
					}
					if !p.isSafeInterior(wid, q) {
						t.Fatalf("layout %d worker %d: point %v expected safe", li, wid, q)
					}
					got, ok := p.Locate(q)
					if !ok || got != wid {
						t.Fatalf("layout %d worker %d: Locate(%v) = (%d, %v)", li, wid, q, got, ok)
					}
					for peer := WorkerID(0); int(peer) < len(cfg.Sites); peer++ {
						if peer != wid && p.sees(peer, q) {
							t.Fatalf("layout %d worker %d: peer %d unexpectedly sees safe point %v", li, wid, peer, q)
						}
					}
				}
			}
		}
	}

	// Verify replica implements DirtyReporter + DirectFlushEntity and keeps
	// AllDirectReporters true, and that border exit removes w.published entry.
	srv, err := NewPartitionedServer(ServerConfig{CellSize: 8}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	workers := srv.Workers()
	a, b := workers[0], workers[1]
	for _, w := range workers {
		w.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) { return []byte("gone"), nil })
	}
	// Put an entity near the border, replicate to b, then move deep into a's safeInterior.
	e := person(10, -52)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	driveWorker(t, b)
	if _, ok := b.Replica(10); !ok {
		t.Fatal("expected replica on b")
	}
	if !b.reg.AllDirectReporters() {
		t.Fatal("replica broke AllDirectReporters fast path")
	}
	if a.published[10] == nil {
		t.Fatal("expected border publication entry")
	}
	e.SetPosition(-140, 0)
	driveWorker(t, a)
	driveWorker(t, b)
	if _, ok := b.Replica(10); ok {
		t.Fatal("replica did not exit after moving to safe interior")
	}
	if a.published[10] != nil {
		t.Fatal("safe interior entity retained stale publication entry")
	}
}

func TestPartitionKnowersAndRouteDrain(t *testing.T) {
	srv, err := NewPartitionedServer(ServerConfig{CellSize: 8}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	workers := srv.Workers()
	a, b := workers[0], workers[1]
	for _, w := range workers {
		w.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) { return []byte("gone"), nil })
	}

	// Verify SessionsKnowing matches interest manager across enter, handoff,
	// exit, and RemoveFOI while not requiring interestMu during read.
	sess := &Session{ID: 77}
	route := &sessionRoute{session: sess}
	a.gateway.routes.Store(77, route)
	a.routeSession(route)
	avatar := person(1, -52)
	nearby := person(2, -51)
	if err := a.SpawnAvatar(sess, avatar, AvatarOptions{FOIRadius: 10, FOIMargin: 2}); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateEntity(nearby); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	// Before the listener has a real connection, check the raw knower index directly.
	a.knowersMu.RLock()
	gotA1 := slices.Clone(a.knownByEntity[1])
	gotA2 := slices.Clone(a.knownByEntity[2])
	a.knowersMu.RUnlock()
	if !slices.Equal(gotA1, []int64{77}) || !slices.Equal(gotA2, []int64{77}) {
		t.Fatalf("unexpected knowers on a: %v %v", gotA1, gotA2)
	}
	// Verify quiet route skips idle ticks and wakes on new input.
	var msgs int
	a.OnMessage(func(_ *Session, _ []byte) { msgs++ })
	a.drainRoutes()
	if !route.quiet.Load() {
		t.Fatal("expected idle route to become quiet after drain")
	}
	route.mu.Lock()
	route.queued = append(route.queued, pendingMsg{kind: msgMessage, sess: sess, data: []byte("hi")})
	route.quiet.Store(false)
	route.mu.Unlock()
	a.drainRoutes()
	if msgs != 1 || !route.quiet.Load() {
		t.Fatalf("msgs=%d quiet=%v", msgs, route.quiet.Load())
	}

	// Transfer avatar across border to b; knowers must move from a to b.
	driveWorker(t, b)
	avatar.SetPosition(-48, 0)
	driveWorker(t, a)
	driveWorker(t, b)
	a.knowersMu.RLock()
	if len(a.knownByEntity[1]) != 0 || len(a.knownByEntity[2]) != 0 {
		a.knowersMu.RUnlock()
		t.Fatalf("stale knowers left on source worker a: %v", a.knownByEntity)
	}
	a.knowersMu.RUnlock()
	b.knowersMu.RLock()
	gotB1 := slices.Clone(b.knownByEntity[1])
	gotB2 := slices.Clone(b.knownByEntity[2])
	b.knowersMu.RUnlock()
	if !slices.Equal(gotB1, []int64{77}) || !slices.Equal(gotB2, []int64{77}) {
		t.Fatalf("expected knowers on destination worker b: %v %v", gotB1, gotB2)
	}
	// RemoveFOI clears knowers on b.
	b.RemoveFOI(77)
	b.knowersMu.RLock()
	if len(b.knownByEntity) != 0 || b.hasKnown.Load() {
		b.knowersMu.RUnlock()
		t.Fatalf("RemoveFOI left stale knowers: %v", b.knownByEntity)
	}
	b.knowersMu.RUnlock()
}
