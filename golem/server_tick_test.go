package golem

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	golemclient "github.com/demiurgos-hub/golem-engine/golem-go-client"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	"github.com/demiurgos-hub/golem-engine/golem/pb"
)

// serverMessageFields splits one received message into its ServerMessage
// fields, in order.
func serverMessageFields(t *testing.T, msg []byte) (fields []int, payloads [][]byte) {
	t.Helper()
	rd := pb.NewReader(msg)
	for !rd.Done() {
		field, wire := rd.Tag()
		if wire != 2 {
			t.Fatalf("wire type %d", wire)
		}
		fields = append(fields, field)
		payloads = append(payloads, rd.Bytes())
	}
	return fields, payloads
}

func decodeTestServerTick(t *testing.T, payload []byte) (tick uint64, rate uint32) {
	t.Helper()
	rd := pb.NewReader(payload)
	for !rd.Done() {
		switch field, wire := rd.Tag(); {
		case field == 1 && wire == 0:
			tick = rd.Uint64()
		case field == 2 && wire == 0:
			rate = rd.Uint32()
		default:
			rd.Skip(wire)
		}
	}
	return tick, rate
}

func runTickServer(t *testing.T, send bool) (*Server, *websocket.Conn) {
	t.Helper()
	srv := NewServer(ServerConfig{TickRate: 20, Transport: golemnet.TransportWebSocket, StateUpdateLane: StateUpdateLaneStream, SendServerTicks: send})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	conn := mustDialGameClient(t, "ws"+httpSrv.URL[4:])
	t.Cleanup(func() { conn.CloseNow() })
	waitForSessionIDs(t, srv, 1)
	return srv, conn
}

// readMessagesFor reads messages until d has passed.
func readMessagesFor(t *testing.T, conn *websocket.Conn, d time.Duration) [][]byte {
	t.Helper()
	var out [][]byte
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		_, msg, err := conn.Read(ctx)
		cancel()
		if err != nil {
			break
		}
		out = append(out, msg)
	}
	return out
}

// TestServerTicksLeadReplicationBatches checks that with SendServerTicks a
// replication batch starts with the ServerTick of its tick, and that an idle
// session gets one about once per second.
func TestServerTicksLeadReplicationBatches(t *testing.T) {
	srv, conn := runTickServer(t, true)
	if err := srv.Post(func(s *Server) { _ = s.CreateEntity(&worldOrderEntity{id: 1, full: []byte{1}}) }); err != nil {
		t.Fatal(err)
	}
	var sawBatch, sawHeartbeat bool
	var lastTick uint64
	for _, msg := range readMessagesFor(t, conn, 1300*time.Millisecond) {
		fields, payloads := serverMessageFields(t, msg)
		if len(fields) == 0 {
			t.Fatal("empty message")
		}
		if fields[0] != serverMessageServerTickField {
			// A later batch of a tick goes without the frame.
			if lastTick == 0 {
				t.Fatalf("first message fields %v do not start with a ServerTick", fields)
			}
			continue
		}
		tick, rate := decodeTestServerTick(t, payloads[0])
		if rate != 20 || tick <= lastTick {
			t.Fatalf("ServerTick tick %d rate %d after tick %d", tick, rate, lastTick)
		}
		lastTick = tick
		if len(fields) > 1 && fields[1] == serverMessageEntityField {
			sawBatch = true
		}
		if len(fields) == 1 {
			if tick%20 != 0 {
				t.Fatalf("heartbeat at tick %d, want a multiple of the tick rate", tick)
			}
			sawHeartbeat = true
		}
	}
	if !sawBatch || !sawHeartbeat {
		t.Fatalf("saw a tick-led batch %t, a heartbeat %t", sawBatch, sawHeartbeat)
	}
}

// Without SendServerTicks nothing changes on the wire.
func TestServerTicksOffByDefault(t *testing.T) {
	srv, conn := runTickServer(t, false)
	if err := srv.Post(func(s *Server) { _ = s.CreateEntity(&worldOrderEntity{id: 1, full: []byte{1}}) }); err != nil {
		t.Fatal(err)
	}
	msgs := readMessagesFor(t, conn, 1200*time.Millisecond)
	if len(msgs) == 0 {
		t.Fatal("no replication received")
	}
	for _, msg := range msgs {
		fields, _ := serverMessageFields(t, msg)
		for _, f := range fields {
			if f == serverMessageServerTickField {
				t.Fatal("ServerTick sent without SendServerTicks")
			}
		}
	}
}

// tickRecorder records the Go client's ServerTick while each update applies.
type tickRecorder struct {
	client *golemclient.GameClient
	mu     sync.Mutex
	ticks  []uint64
}

func (r *tickRecorder) ApplyUpdate(any) {
	tick, _ := r.client.ServerTick()
	r.mu.Lock()
	r.ticks = append(r.ticks, tick)
	r.mu.Unlock()
}
func (r *tickRecorder) ApplyCompactUpdate([]byte) {}
func (r *tickRecorder) Get(int64) any             { return nil }

// TestServerTicksReachTheGoClient joins a real server to the Go client: the
// spawn applies with the tick it was sent in, and the estimate follows the
// server's tick.
func TestServerTicksReachTheGoClient(t *testing.T) {
	srv := NewServer(ServerConfig{TickRate: 20, Transport: golemnet.TransportWebSocket, StateUpdateLane: StateUpdateLaneStream, SendServerTicks: true})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	defer func() { cancel(); <-done }()

	rec := &tickRecorder{}
	client := golemclient.NewGameClient(golemclient.GameClientOptions{
		EntityManager: rec,
		DecodeEntity:  func(b []byte) (any, error) { return b, nil },
	})
	rec.client = client
	if err := client.Connect(ctx, golemclient.ConnectOptions{Transport: golemclient.TransportWebSocket, URL: "ws" + httpSrv.URL[4:]}); err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect()
	waitForSessionIDs(t, srv, 1)
	spawnTick := make(chan uint64, 1)
	if err := srv.Post(func(s *Server) {
		_ = s.CreateEntity(&worldOrderEntity{id: 1, full: []byte{1}})
		spawnTick <- s.Tick()
	}); err != nil {
		t.Fatal(err)
	}
	want := <-spawnTick
	deadline := time.Now().Add(3 * time.Second)
	for {
		rec.mu.Lock()
		n := len(rec.ticks)
		rec.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no update applied")
		}
		time.Sleep(5 * time.Millisecond)
	}
	rec.mu.Lock()
	got := rec.ticks[0]
	rec.mu.Unlock()
	// The entity is created in a posted task and replicated at the end of
	// the same tick.
	if got != want {
		t.Fatalf("spawn applied with ServerTick %d, created in tick %d", got, want)
	}
	if client.ServerTickRate() != 20 {
		t.Fatalf("ServerTickRate() = %d", client.ServerTickRate())
	}
	// Idle for over a second: heartbeats keep the estimate on the server.
	time.Sleep(1200 * time.Millisecond)
	estimate, ok := client.EstimateServerTick(time.Now())
	current := make(chan uint64, 1)
	if err := srv.Post(func(s *Server) { current <- s.Tick() }); err != nil {
		t.Fatal(err)
	}
	server := float64(<-current)
	if tick, _ := client.ServerTick(); !ok || tick <= want || estimate < server-3 || estimate > server+1 {
		t.Fatalf("after idling: ServerTick %d, estimate %v (%t), server at %v", tick, estimate, ok, server)
	}
}

// TestServerTicksStampEveryStreamMessage sends world data and a stream event
// from the same posted task that spawns an entity, the order a game uses:
// the world update and the event are queued before replication runs. Each of
// them, and the spawn, must follow the ServerTick of the tick they were
// queued in, so a client never reads the previous tick for them.
func TestServerTicksStampEveryStreamMessage(t *testing.T) {
	srv, conn := runTickServer(t, true)
	sid := waitForSessionIDs(t, srv, 1)[0]
	// Post after a heartbeat, so the session holds an older tick. (One read
	// window: the WebSocket closes when a read's context ends.)
	posted := make(chan uint64, 1)
	time.AfterFunc(1100*time.Millisecond, func() {
		if err := srv.Post(func(s *Server) {
			if err := s.SendWorldData(sid, &sessionWorldData{name: "Weather", payload: []byte{1}}); err != nil {
				t.Error(err)
			}
			if err := s.SendServerEvent(sid, EventStream, []byte{2}); err != nil {
				t.Error(err)
			}
			_ = s.CreateEntity(&worldOrderEntity{id: 1, full: []byte{3}})
			posted <- s.Tick()
		}); err != nil {
			t.Error(err)
		}
	})
	msgs := readMessagesFor(t, conn, 1600*time.Millisecond)
	want := <-posted
	var stamp uint64
	seen := map[int]bool{}
	for _, msg := range msgs {
		fields, payloads := serverMessageFields(t, msg)
		for i, field := range fields {
			switch field {
			case serverMessageServerTickField:
				stamp, _ = decodeTestServerTick(t, payloads[i])
			case serverMessageWorldField, serverMessageEventField, serverMessageEntityField:
				if stamp != want {
					t.Fatalf("field %d of the posted task follows ServerTick %d, want %d", field, stamp, want)
				}
				seen[field] = true
			}
		}
	}
	if !seen[serverMessageWorldField] || !seen[serverMessageEventField] || !seen[serverMessageEntityField] {
		t.Fatalf("saw fields %v", seen)
	}
}

// TestServerTicksStampTheConnectSnapshot connects to a running server that
// already holds world data and an entity: the initial snapshot, written
// before the session is listed, must follow a ServerTick too, so the
// client's first world and entity callbacks know the tick.
func TestServerTicksStampTheConnectSnapshot(t *testing.T) {
	srv := NewServer(ServerConfig{TickRate: 20, Transport: golemnet.TransportWebSocket, StateUpdateLane: StateUpdateLaneStream, SendServerTicks: true})
	srv.World.Set(&sessionWorldData{name: "Weather", payload: []byte{1}})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	for deadline := time.Now().Add(5 * time.Second); !srv.Running(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("server not running")
		}
	}
	created := make(chan uint64, 1)
	if err := srv.Post(func(s *Server) {
		_ = s.CreateEntity(&worldOrderEntity{id: 1, full: []byte{3}})
		created <- s.Tick()
	}); err != nil {
		t.Fatal(err)
	}
	after := <-created
	time.Sleep(100 * time.Millisecond) // a few ticks later
	conn := mustDialGameClient(t, "ws"+httpSrv.URL[4:])
	t.Cleanup(func() { conn.CloseNow() })
	var stamp uint64
	seen := map[int]bool{}
	for _, msg := range readMessagesFor(t, conn, 300*time.Millisecond) {
		fields, payloads := serverMessageFields(t, msg)
		for i, field := range fields {
			switch field {
			case serverMessageServerTickField:
				stamp, _ = decodeTestServerTick(t, payloads[i])
			case serverMessageWorldField, serverMessageEntityField:
				if !seen[field] && stamp <= after {
					t.Fatalf("first field %d follows ServerTick %d, want a tick after %d", field, stamp, after)
				}
				seen[field] = true
			}
		}
	}
	if !seen[serverMessageWorldField] || !seen[serverMessageEntityField] {
		t.Fatalf("saw fields %v", seen)
	}
}
