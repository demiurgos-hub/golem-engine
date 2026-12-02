package golem

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

// idleBenchEntity behaves like a generated entity without tick logic: its
// accessors take its mutex, FlushUpdate returns nil while nothing changed,
// and setters mark it dirty. With report it accepts the registry's dirty
// handle, as a generated entity registered without a wrapper does; without,
// the registry polls it, as it polls wrapped and hand-written entities.
type idleBenchEntity struct {
	mu       sync.Mutex
	id       int64
	x, y     float32
	dirty    bool
	revision uint64
	report   bool
	handle   *DirtyHandle
}

func (e *idleBenchEntity) BindDirtyHandle(h *DirtyHandle) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.report {
		return false
	}
	e.handle = h
	return true
}

func (e *idleBenchEntity) EntityID() int64      { return e.id }
func (e *idleBenchEntity) SetEntityID(id int64) { e.id = id }
func (e *idleBenchEntity) TypeName() string     { return "Terrain" }
func (e *idleBenchEntity) IsGlobal() bool       { return false }
func (e *idleBenchEntity) IsPersistent() bool   { return true }
func (e *idleBenchEntity) Position() (float32, float32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.x, e.y
}
func (e *idleBenchEntity) StateRevision() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.revision
}
func (e *idleBenchEntity) SetPosition(x, y float32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.x != x || e.y != y {
		e.x, e.y = x, y
		if !e.dirty && e.handle != nil {
			e.handle.Mark()
		}
		e.dirty = true
		e.revision++
	}
}
func (e *idleBenchEntity) FlushUpdate() ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.dirty {
		return nil, nil
	}
	e.dirty = false
	return []byte{byte(e.revision)}, nil
}
func (e *idleBenchEntity) FullUpdate() ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return []byte{byte(e.id), byte(e.revision)}, nil
}

// BenchmarkIdleWorldTick measures whole ticks of a world of 16,384 static
// entities, one per 32 m chunk on a 4 km square, with a 32 m interest grid:
// without clients, and with clients whose avatars stand still or walk. The
// ticks run as the loop runs them, without the ticker. The spaces=4 cases
// deal the entities and avatars round-robin over spaces 0-3, and the stray
// case puts a single entity outside space 0. In the reporting cases
// the entities report their changes to the registry instead of being polled
// by every flush.
func BenchmarkIdleWorldTick(b *testing.B) {
	for _, tc := range []struct {
		name    string
		clients int
		moving  bool
		spaces  int
		stray   bool
		report  bool
	}{
		{"clients=0", 0, false, 1, false, false},
		{"clients=4/standing", 4, false, 1, false, false},
		{"clients=4/moving", 4, true, 1, false, false},
		{"spaces=4/clients=0", 0, false, 4, false, false},
		{"spaces=4/clients=4/standing", 4, false, 4, false, false},
		{"spaces=4/clients=4/moving", 4, true, 4, false, false},
		{"stray/clients=4/moving", 4, true, 1, true, false},
		{"reporting/clients=0", 0, false, 1, false, true},
		{"reporting/clients=4/moving", 4, true, 1, false, true},
		{"reporting+spaces=4/clients=4/moving", 4, true, 4, false, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			benchmarkIdleWorldTick(b, tc.clients, tc.moving, tc.spaces, tc.stray, tc.report)
		})
	}
}

func benchmarkIdleWorldTick(b *testing.B, clients int, moving bool, spaces int, stray, report bool) {
	const side = 128 // 128 x 128 chunks of 32 m
	log.SetOutput(io.Discard)
	s := NewServer(ServerConfig{Transport: golemnet.TransportWebSocket, StateUpdateLane: StateUpdateLaneStream, CellSize: 32})
	s.SetRemovalSerializer(func(id int64, _ uint64) ([]byte, error) { return []byte("removed"), nil })
	for i := 0; i < side*side; i++ {
		e := &idleBenchEntity{x: float32(i%side)*32 + 16, y: float32(i/side)*32 + 16, report: report}
		space := SpaceID(i % spaces)
		if stray && i == 0 {
			space = 9
		}
		if err := s.CreateEntityIn(space, e); err != nil {
			b.Fatal(err)
		}
	}
	httpServer := httptest.NewServer(s.Handler())
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(func() {
		cancel()
		httpServer.Close()
		for deadline := time.Now().Add(2 * time.Second); len(s.listener.SessionIDs()) > 0 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		log.SetOutput(os.Stderr)
	})
	for i := 0; i < clients; i++ {
		conn, _, err := websocket.Dial(ctx, "ws"+httpServer.URL[4:], nil)
		if err != nil {
			b.Fatal(err)
		}
		conn.SetReadLimit(1 << 24)
		b.Cleanup(func() { conn.CloseNow() })
		go func() {
			for {
				if _, _, err := conn.Read(ctx); err != nil {
					return
				}
			}
		}()
	}
	var avatars []*idleBenchEntity
	if clients > 0 {
		for i, sid := range waitForSessionIDs(b, s, clients) {
			a := &idleBenchEntity{x: float32(1000 + 200*i), y: 1000, report: report}
			if err := s.CreateEntityIn(SpaceID(i%spaces), a); err != nil {
				b.Fatal(err)
			}
			s.AssignFOI(sid, a.id, 64, 8)
			avatars = append(avatars, a)
		}
	}
	interval := time.Second / 20
	dt := interval.Seconds()
	tick := func(i int) {
		if moving {
			for j, a := range avatars {
				// Walk 0.25 m per tick (5 m/s), back and forth along x.
				step := float32(i%400) * 0.25
				if (i/400)%2 == 1 {
					step = 100 - step
				}
				a.SetPosition(float32(1000+200*j)+step, 1000)
			}
		}
		if err := s.runTick(dt, interval); err != nil {
			b.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		tick(i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tick(i)
	}
	b.ReportMetric(float64(side*side), "entities")
}
