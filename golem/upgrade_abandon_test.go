package golem

import (
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

// TestLifecycleEventsSurviveAFullQueue fills the queue with messages: a
// connect, disconnect or abandoned upgrade must still arrive, in order, while
// messages behind them are dropped as before.
func TestLifecycleEventsSurviveAFullQueue(t *testing.T) {
	srv := NewServer(ServerConfig{Transport: golemnet.TransportWebSocket, StateUpdateLane: StateUpdateLaneStream})
	srv.OnUpgrade(func(*http.Request) (any, error) { return nil, nil })
	filler := &Session{ID: 1}
	for i := 0; i < msgQueueCap; i++ {
		srv.enqueue(pendingMsg{kind: msgMessage, sess: filler})
	}
	late := &Session{ID: 2, Data: "char-2"}
	srv.enqueueConnect(late)
	srv.enqueueMessage(late, []byte{1}) // queue full: dropped
	srv.enqueueDisconnect(late)
	srv.enqueueUpgradeAbandoned("char-3")

	var order []string
	messages := 0
	srv.OnConnect(func(s *Session) { order = append(order, "connect "+s.Data.(string)) })
	srv.OnMessage(func(s *Session, _ []byte) {
		if s == late {
			order = append(order, "late message")
		}
		messages++
	})
	srv.OnDisconnect(func(s *Session) { order = append(order, "disconnect "+s.Data.(string)) })
	srv.OnUpgradeAbandoned(func(d any) { order = append(order, "abandoned "+d.(string)) })
	srv.drainMessages()
	if want := []string{"connect char-2", "disconnect char-2", "abandoned char-3"}; !slices.Equal(order, want) || messages != msgQueueCap {
		t.Fatalf("order %v after %d messages, want %v after %d", order, messages, want, msgQueueCap)
	}
	// The overflow emptied: the queue accepts messages again.
	srv.enqueueMessage(late, []byte{2})
	srv.drainMessages()
	if order[len(order)-1] != "late message" {
		t.Fatalf("message after the overflow drained: %v", order)
	}
}

type upgradeServerProbe struct {
	srv       *Server
	url       string
	inTick    atomic.Bool
	mu        sync.Mutex
	connects  []any
	abandoned []any
	inTickAt  []bool
	running   []bool
}

// startUpgradeServer runs a server whose OnUpgrade returns data, mounted on
// an httptest server, and records connects and abandoned upgrades.
func startUpgradeServer(t *testing.T, tickRate int, upgrade func(*http.Request) (any, error)) (*upgradeServerProbe, context.CancelFunc, <-chan error) {
	t.Helper()
	p := &upgradeServerProbe{srv: NewServer(ServerConfig{TickRate: tickRate, Transport: golemnet.TransportWebSocket, StateUpdateLane: StateUpdateLaneStream})}
	p.srv.OnUpgrade(upgrade)
	p.srv.OnTickStart(func(uint64) { p.inTick.Store(true) })
	p.srv.OnTickEnd(func(uint64, time.Duration) { p.inTick.Store(false) })
	p.srv.OnConnect(func(s *Session) { p.mu.Lock(); p.connects = append(p.connects, s.Data); p.mu.Unlock() })
	p.srv.OnDisconnect(func(*Session) { t.Error("OnDisconnect without OnConnect") })
	p.srv.OnUpgradeAbandoned(func(d any) {
		p.mu.Lock()
		p.abandoned = append(p.abandoned, d)
		p.inTickAt = append(p.inTickAt, p.inTick.Load())
		p.running = append(p.running, p.srv.Running())
		p.mu.Unlock()
	})
	httpServer := httptest.NewServer(p.srv.Handler())
	t.Cleanup(httpServer.Close)
	p.url = httpServer.URL
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.srv.Run(ctx) }()
	t.Cleanup(cancel)
	waitUntil(t, "Run", p.srv.Running)
	return p, cancel, done
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (p *upgradeServerProbe) snapshot() (connects, abandoned []any, inTick, running []bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.connects), slices.Clone(p.abandoned), slices.Clone(p.inTickAt), slices.Clone(p.running)
}

func TestUpgradeAbandonedRunsOnTheTickGoroutine(t *testing.T) {
	p, _, _ := startUpgradeServer(t, 50, func(*http.Request) (any, error) { return "char-1", nil })
	// A plain GET passes OnUpgrade, then the WebSocket accept fails.
	resp, err := http.Get(p.url)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	waitUntil(t, "abandoned upgrade", func() bool { _, a, _, _ := p.snapshot(); return len(a) > 0 })
	time.Sleep(50 * time.Millisecond)
	connects, abandoned, inTick, running := p.snapshot()
	if len(connects) != 0 || !slices.Equal(abandoned, []any{"char-1"}) || !inTick[0] || !running[0] {
		t.Fatalf("connects %v abandoned %v in tick %v running %v", connects, abandoned, inTick, running)
	}
}

// TestShutdownReportsUpgradesInFlight stops the server while one upgrade is
// inside OnUpgrade and another has connected but the stopped loop never
// delivered its OnConnect: Run reports both as abandoned before it returns.
func TestShutdownReportsUpgradesInFlight(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	// One tick per second: the connect waits in the queue when Run stops.
	p, cancel, done := startUpgradeServer(t, 1, func(r *http.Request) (any, error) {
		if r.URL.Query().Get("block") != "" {
			close(entered)
			<-release
			return "blocked", nil
		}
		calls.Add(1)
		return "queued", nil
	})
	wsURL := "ws" + p.url[4:]
	dialCtx, stopDial := context.WithCancel(context.Background())
	defer stopDial()
	c, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	waitUntil(t, "queued connect", func() bool { return len(p.srv.msgQueue) > 0 })
	go func() {
		if c, _, err := websocket.Dial(dialCtx, wsURL+"?block=1", nil); err == nil {
			defer c.CloseNow()
			_, _, _ = c.Read(dialCtx)
		}
	}()
	<-entered
	cancel()
	// Run cannot return before the blocked upgrade finishes.
	go func() {
		time.Sleep(100 * time.Millisecond)
		close(release)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	connects, abandoned, inTick, running := p.snapshot()
	slices.SortFunc(abandoned, func(a, b any) int {
		if a.(string) < b.(string) {
			return -1
		}
		return 1
	})
	if len(connects) != 0 || !slices.Equal(abandoned, []any{"blocked", "queued"}) {
		t.Fatalf("connects %v abandoned %v", connects, abandoned)
	}
	for i := range inTick {
		if inTick[i] || running[i] {
			t.Fatalf("shutdown report %d: in tick %v running %v", i, inTick[i], running[i])
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("OnUpgrade calls = %d", calls.Load())
	}
}

// TestPanickingHookKeepsTheBatchTail panics in a game message hook while an
// abandoned upgrade and a connect wait behind it in the same batch: Run's
// shutdown cleanup must still report both.
func TestPanickingHookKeepsTheBatchTail(t *testing.T) {
	srv := NewServer(ServerConfig{Transport: golemnet.TransportWebSocket, StateUpdateLane: StateUpdateLaneStream})
	srv.OnUpgrade(func(*http.Request) (any, error) { return nil, nil })
	var abandoned []any
	srv.OnUpgradeAbandoned(func(d any) { abandoned = append(abandoned, d) })
	srv.OnMessage(func(*Session, []byte) { panic("game hook") })
	srv.enqueueMessage(&Session{ID: 1}, []byte{1})
	srv.enqueueUpgradeAbandoned("char-9")
	srv.enqueueConnect(&Session{ID: 2, Data: "char-10"})
	func() {
		defer func() { _ = recover() }()
		srv.drainMessages()
	}()
	srv.finishSessionEvents()
	if !slices.Equal(abandoned, []any{"char-9", "char-10"}) {
		t.Fatalf("abandoned %v, want [char-9 char-10]", abandoned)
	}
}

// TestSessionReservationsBoundTheQueue stalls the tick (no Run) and fills the
// session reservations: the next request is refused before OnUpgrade, and a
// reservation returns once the tick delivers the session's disconnect.
func TestSessionReservationsBoundTheQueue(t *testing.T) {
	srv := NewServer(ServerConfig{Transport: golemnet.TransportWebSocket, StateUpdateLane: StateUpdateLaneStream})
	var upgrades atomic.Int32
	srv.OnUpgrade(func(*http.Request) (any, error) { upgrades.Add(1); return "c", nil })
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()
	wsURL := "ws" + httpServer.URL[4:]
	reservations := func() int { srv.msgMu.Lock(); defer srv.msgMu.Unlock(); return srv.sessionReservations }
	srv.msgMu.Lock()
	srv.sessionReservations = maxSessionReservations - 1
	srv.msgMu.Unlock()

	c, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "queued connect", func() bool { return len(srv.msgQueue) > 0 })
	_, resp, err := websocket.Dial(context.Background(), wsURL, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable || upgrades.Load() != 1 {
		t.Fatalf("second request: err %v resp %v upgrades %d; want 503 before OnUpgrade", err, resp, upgrades.Load())
	}
	c.CloseNow()
	waitUntil(t, "queued disconnect", func() bool { return len(srv.msgQueue) == 2 })
	srv.drainMessages()
	if got := reservations(); got != maxSessionReservations-1 {
		t.Fatalf("reservations after the disconnect = %d, want %d", got, maxSessionReservations-1)
	}
}

// blockingWriter blocks every write until released.
type blockingWriter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return len(p), nil
}

// TestDroppedEventLogDoesNotHoldTheQueue blocks the log while a full queue
// drops a message: taking events must not wait for the log.
func TestDroppedEventLogDoesNotHoldTheQueue(t *testing.T) {
	srv := NewServer(ServerConfig{Transport: golemnet.TransportWebSocket, StateUpdateLane: StateUpdateLaneStream})
	for i := 0; i < msgQueueCap; i++ {
		srv.msgQueue <- pendingMsg{kind: msgMessage, sess: &Session{ID: 1}}
	}
	w := &blockingWriter{entered: make(chan struct{}), release: make(chan struct{})}
	log.SetOutput(w)
	defer log.SetOutput(os.Stderr)
	defer close(w.release)
	go srv.enqueue(pendingMsg{kind: msgMessage, sess: &Session{ID: 1}})
	<-w.entered
	took := make(chan int, 1)
	go func() { took <- len(srv.takeSessionEvents()) }()
	select {
	case n := <-took:
		if n != msgQueueCap {
			t.Fatalf("took %d events", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("taking events waited for the log")
	}
}

// TestQueueReleasesBurstCapacity drains a burst far larger than the queue:
// the scratch and overflow slices must not keep its capacity.
func TestQueueReleasesBurstCapacity(t *testing.T) {
	srv := NewServer(ServerConfig{Transport: golemnet.TransportWebSocket, StateUpdateLane: StateUpdateLaneStream})
	for i := 0; i < 4*msgQueueCap; i++ {
		srv.enqueueConnect(&Session{ID: int64(i + 1)})
	}
	if len(srv.msgOverflow) != 3*msgQueueCap {
		t.Fatalf("overflow holds %d", len(srv.msgOverflow))
	}
	connects := 0
	srv.OnConnect(func(*Session) { connects++ })
	srv.drainMessages()
	if connects != 4*msgQueueCap || cap(srv.msgScratch) > msgRetainCap || cap(srv.msgOverflow) > msgRetainCap {
		t.Fatalf("connects %d, scratch cap %d, overflow cap %d", connects, cap(srv.msgScratch), cap(srv.msgOverflow))
	}
}
