package net

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/quic-go/http3"
	"github.com/demiurgos-hub/webtransport-go"
)

// upgradeLedger records what a listener reported for each accepted upgrade.
type upgradeLedger struct {
	mu          sync.Mutex
	connects    []any
	disconnects []any
	abandoned   []any
}

func watchUpgrades(l *Listener, data string) *upgradeLedger {
	u := &upgradeLedger{}
	l.OnUpgrade(func(*http.Request) (any, error) { return data, nil })
	l.OnConnect(func(s *Session) { u.mu.Lock(); u.connects = append(u.connects, s.Data); u.mu.Unlock() })
	l.OnDisconnect(func(s *Session) { u.mu.Lock(); u.disconnects = append(u.disconnects, s.Data); u.mu.Unlock() })
	l.OnUpgradeAbandoned(func(d any) { u.mu.Lock(); u.abandoned = append(u.abandoned, d); u.mu.Unlock() })
	return u
}

func (u *upgradeLedger) counts() (connects, disconnects, abandoned int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.connects), len(u.disconnects), len(u.abandoned)
}

// waitAbandoned waits for one abandoned upgrade carrying data and checks
// that no session was reported, now and a little later.
func (u *upgradeLedger) waitAbandoned(t *testing.T, data string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, _, a := u.counts()
		if a > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	u.checkAbandonedOnce(t, data)
}

func (u *upgradeLedger) checkAbandonedOnce(t *testing.T, data string) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.abandoned) != 1 || u.abandoned[0] != data || len(u.connects) != 0 || len(u.disconnects) != 0 {
		t.Fatalf("abandoned %v, connects %v, disconnects %v; want one abandoned %q", u.abandoned, u.connects, u.disconnects, data)
	}
}

// waitFor polls cond until it holds or a deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func listenerClosing(l *Listener) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.closing
}

// blockSnapshotUntil makes the initial snapshot wait for release and then
// write more than any socket buffer holds, so a client that dropped the
// connection meanwhile makes the write fail.
func blockSnapshotUntil(l *Listener, started chan<- struct{}, release <-chan struct{}) {
	l.SetEntitySnapshotFunc(func(int64) ([]EntitySnapshot, error) {
		close(started)
		<-release
		snaps := make([]EntitySnapshot, 512)
		for i := range snaps {
			snaps[i] = EntitySnapshot{EntityID: int64(i + 1), Data: bytes.Repeat([]byte{1}, 32<<10)}
		}
		return snaps, nil
	})
}

func TestUpgradeAbandonedWebSocket(t *testing.T) {
	newServer := func(t *testing.T, l *Listener) string {
		s := httptest.NewServer(l.WebSocketHandler())
		t.Cleanup(s.Close)
		return "ws" + s.URL[4:]
	}

	t.Run("accept fails", func(t *testing.T) {
		l := NewListener(registry.NewRegistry(), Config{})
		u := watchUpgrades(l, "char-1")
		url := newServer(t, l)
		// A plain GET passes auth but is no WebSocket handshake.
		resp, err := http.Get("http" + url[2:])
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		u.waitAbandoned(t, "char-1")
	})

	t.Run("snapshot fails", func(t *testing.T) {
		l := NewListener(registry.NewRegistry(), Config{})
		u := watchUpgrades(l, "char-2")
		l.SetWorldSnapshotFunc(func() ([][]byte, error) { return nil, errors.New("no world") })
		c, _, err := websocket.Dial(context.Background(), newServer(t, l), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		u.waitAbandoned(t, "char-2")
	})

	t.Run("client drops during snapshot", func(t *testing.T) {
		l := NewListener(registry.NewRegistry(), Config{})
		u := watchUpgrades(l, "char-3")
		started, release := make(chan struct{}), make(chan struct{})
		blockSnapshotUntil(l, started, release)
		c, _, err := websocket.Dial(context.Background(), newServer(t, l), nil)
		if err != nil {
			t.Fatal(err)
		}
		<-started
		c.CloseNow()
		close(release)
		u.waitAbandoned(t, "char-3")
	})

	t.Run("connected then dropped", func(t *testing.T) {
		l := NewListener(registry.NewRegistry(), Config{})
		u := watchUpgrades(l, "char-4")
		c, _, err := websocket.Dial(context.Background(), newServer(t, l), nil)
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "OnConnect", func() bool { n, _, _ := u.counts(); return n == 1 })
		c.CloseNow()
		waitFor(t, "OnDisconnect", func() bool { _, n, _ := u.counts(); return n == 1 })
		time.Sleep(50 * time.Millisecond)
		if _, _, a := u.counts(); a != 0 {
			t.Fatal("a session that connected was also reported abandoned")
		}
	})

	t.Run("shutdown during OnUpgrade", func(t *testing.T) {
		l := NewListener(registry.NewRegistry(), Config{})
		u := watchUpgrades(l, "char-5")
		entered, release := make(chan struct{}), make(chan struct{})
		l.OnUpgrade(func(*http.Request) (any, error) { close(entered); <-release; return "char-5", nil })
		url := newServer(t, l)
		go func() {
			if c, _, err := websocket.Dial(context.Background(), url, nil); err == nil {
				defer c.CloseNow()
				_, _, _ = c.Read(context.Background())
			}
		}()
		<-entered
		closed := make(chan struct{})
		go func() { l.CloseSessions(); close(closed) }()
		waitFor(t, "closing", func() bool { return listenerClosing(l) })
		close(release)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("CloseSessions did not return")
		}
		// CloseSessions returns only after the hook ran.
		u.checkAbandonedOnce(t, "char-5")
	})

	t.Run("shutdown during snapshot", func(t *testing.T) {
		l := NewListener(registry.NewRegistry(), Config{})
		u := watchUpgrades(l, "char-6")
		started, release := make(chan struct{}), make(chan struct{})
		blockSnapshotUntil(l, started, release)
		c, _, err := websocket.Dial(context.Background(), newServer(t, l), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		<-started
		closed := make(chan struct{})
		go func() { l.CloseSessions(); close(closed) }()
		waitFor(t, "closing", func() bool { return listenerClosing(l) })
		close(release)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("CloseSessions did not return")
		}
		u.checkAbandonedOnce(t, "char-6")
	})
}

func TestUpgradeAbandonedWebTransport(t *testing.T) {
	dial := func(ctx context.Context, url string) (*webtransport.Session, error) {
		d := &webtransport.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // Test-only self-signed certificate.
		_, s, err := d.Dial(ctx, url, nil)
		return s, err
	}
	openPrimed := func(t *testing.T, ctx context.Context, s *webtransport.Session) {
		t.Helper()
		stream, err := s.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Write(nil); err != nil {
			t.Fatal(err)
		}
	}
	newListener := func(data string) (*Listener, *upgradeLedger) {
		l := NewListener(registry.NewRegistry(), Config{Transport: TransportWebTransport})
		return l, watchUpgrades(l, data)
	}

	t.Run("upgrade fails", func(t *testing.T) {
		l, u := newListener("char-1")
		url := startTestWebTransportListener(t, l)
		// A plain HTTP/3 GET passes the origin check and auth, but is no
		// WebTransport CONNECT, so Upgrade fails.
		tr := &http3.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // Test-only self-signed certificate.
		defer tr.Close()
		resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(url)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		u.waitAbandoned(t, "char-1")
	})

	t.Run("origin refused before auth", func(t *testing.T) {
		l, u := newListener("char-0")
		var authorized atomic.Int32
		l.OnUpgrade(func(*http.Request) (any, error) { authorized.Add(1); return "char-0", nil })
		url := startTestWebTransportListener(t, l)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		d := &webtransport.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // Test-only self-signed certificate.
		resp, s, err := d.Dial(ctx, url, http.Header{"Origin": {"https://elsewhere.example"}})
		if err == nil {
			s.CloseWithError(0, "")
			t.Fatal("upgrade with a foreign origin succeeded")
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("response %v, want 403", resp)
		}
		time.Sleep(50 * time.Millisecond)
		if c, d, a := u.counts(); authorized.Load() != 0 || c+d+a != 0 {
			t.Fatalf("OnUpgrade ran %d times; connects %d disconnects %d abandoned %d", authorized.Load(), c, d, a)
		}
	})

	t.Run("client drops before opening the stream", func(t *testing.T) {
		l, u := newListener("char-2")
		url := startTestWebTransportListener(t, l)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s, err := dial(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.CloseWithError(0, "gone")
		u.waitAbandoned(t, "char-2")
	})

	t.Run("snapshot fails", func(t *testing.T) {
		l, u := newListener("char-3")
		l.SetWorldSnapshotFunc(func() ([][]byte, error) { return nil, errors.New("no world") })
		url := startTestWebTransportListener(t, l)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s, err := dial(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		defer s.CloseWithError(0, "")
		openPrimed(t, ctx, s)
		u.waitAbandoned(t, "char-3")
	})

	t.Run("client drops during snapshot", func(t *testing.T) {
		l, u := newListener("char-4")
		started, release := make(chan struct{}), make(chan struct{})
		blockSnapshotUntil(l, started, release)
		url := startTestWebTransportListener(t, l)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s, err := dial(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		openPrimed(t, ctx, s)
		<-started
		_ = s.CloseWithError(0, "gone")
		waitFor(t, "session close", func() bool { return s.Context().Err() != nil })
		close(release)
		u.waitAbandoned(t, "char-4")
	})

	t.Run("connected then dropped", func(t *testing.T) {
		l, u := newListener("char-5")
		url := startTestWebTransportListener(t, l)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s, err := dial(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		openPrimed(t, ctx, s)
		waitFor(t, "OnConnect", func() bool { n, _, _ := u.counts(); return n == 1 })
		_ = s.CloseWithError(0, "gone")
		waitFor(t, "OnDisconnect", func() bool { _, n, _ := u.counts(); return n == 1 })
		time.Sleep(50 * time.Millisecond)
		if _, _, a := u.counts(); a != 0 {
			t.Fatal("a session that connected was also reported abandoned")
		}
	})

	t.Run("shutdown during OnUpgrade", func(t *testing.T) {
		l, u := newListener("char-6")
		entered, release := make(chan struct{}), make(chan struct{})
		l.OnUpgrade(func(*http.Request) (any, error) { close(entered); <-release; return "char-6", nil })
		url := startTestWebTransportListener(t, l)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		go func() {
			if s, err := dial(ctx, url); err == nil {
				defer s.CloseWithError(0, "")
				if stream, err := s.OpenStreamSync(ctx); err == nil {
					_, _ = stream.Write(nil)
				}
				<-s.Context().Done()
			}
		}()
		<-entered
		closed := make(chan struct{})
		go func() { l.CloseSessions(); close(closed) }()
		waitFor(t, "closing", func() bool { return listenerClosing(l) })
		close(release)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("CloseSessions did not return")
		}
		u.checkAbandonedOnce(t, "char-6")
	})
}

// TestWebTransportAsksTheOriginPolicyOnce gives the listener a policy that
// allows only its first call: the upgrade must still succeed, because the
// decision made before OnUpgrade carries through Upgrade.
func TestWebTransportAsksTheOriginPolicyOnce(t *testing.T) {
	l := NewListener(registry.NewRegistry(), Config{Transport: TransportWebTransport})
	u := watchUpgrades(l, "char-1")
	var calls atomic.Int32
	l.SetWebTransportCheckOrigin(func(*http.Request) bool { return calls.Add(1) == 1 })
	url := startTestWebTransportListener(t, l)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := &webtransport.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // Test-only self-signed certificate.
	_, s, err := d.Dial(ctx, url, nil)
	if err != nil {
		t.Fatalf("Dial: %v (policy calls %d)", err, calls.Load())
	}
	defer s.CloseWithError(0, "")
	stream, err := s.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write(nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "OnConnect", func() bool { n, _, _ := u.counts(); return n == 1 })
	if calls.Load() != 1 {
		t.Fatalf("origin policy called %d times, want 1", calls.Load())
	}
	if _, _, a := u.counts(); a != 0 {
		t.Fatal("upgrade reported abandoned")
	}
}

// TestUpgradeAbandonedOnPanic panics in the initial snapshot after auth: the
// handler unwinds (net/http and http3 recover it) and the upgrade must still
// be reported once.
func TestUpgradeAbandonedOnPanic(t *testing.T) {
	panicky := func(l *Listener) {
		l.SetEntitySnapshotFunc(func(int64) ([]EntitySnapshot, error) { panic("snapshot serializer") })
	}
	t.Run("websocket", func(t *testing.T) {
		l := NewListener(registry.NewRegistry(), Config{})
		u := watchUpgrades(l, "char-1")
		panicky(l)
		s := httptest.NewServer(l.WebSocketHandler())
		defer s.Close()
		if c, _, err := websocket.Dial(context.Background(), "ws"+s.URL[4:], nil); err == nil {
			defer c.CloseNow()
		}
		u.waitAbandoned(t, "char-1")
	})
	t.Run("webtransport", func(t *testing.T) {
		l := NewListener(registry.NewRegistry(), Config{Transport: TransportWebTransport})
		u := watchUpgrades(l, "char-2")
		panicky(l)
		url := startTestWebTransportListener(t, l)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		d := &webtransport.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // Test-only self-signed certificate.
		_, s, err := d.Dial(ctx, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.CloseWithError(0, "")
		if stream, err := s.OpenStreamSync(ctx); err == nil {
			_, _ = stream.Write(nil)
		}
		u.waitAbandoned(t, "char-2")
	})
}

// admissionLedger counts session admissions and their releases.
type admissionLedger struct {
	mu                sync.Mutex
	admitted, release int
	refuse            bool
}

func (a *admissionLedger) admit() (func(), bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refuse {
		return nil, false
	}
	a.admitted++
	return func() { a.mu.Lock(); a.release++; a.mu.Unlock() }, true
}

func (a *admissionLedger) counts() (admitted, released int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.admitted, a.release
}

// TestSessionAdmission checks that the listener releases an admission itself
// exactly when no hook reports the request, and refuses requests admission
// refuses before OnUpgrade.
func TestSessionAdmission(t *testing.T) {
	plainGet := func(t *testing.T, l *Listener) {
		s := httptest.NewServer(l.WebSocketHandler())
		defer s.Close()
		// A panicking hook resets the connection, so the GET may fail.
		if resp, err := http.Get(s.URL); err == nil {
			resp.Body.Close()
		}
	}
	for _, tc := range []struct {
		name         string
		upgrade      func(*http.Request) (any, error)
		abandonHook  bool
		wantReleased int
	}{
		{"refused by OnUpgrade", func(*http.Request) (any, error) { return nil, errors.New("no") }, true, 1},
		{"OnUpgrade panics", func(*http.Request) (any, error) { panic("auth") }, true, 1},
		{"no OnUpgrade, accept fails", nil, true, 1},
		{"abandoned and reported", func(*http.Request) (any, error) { return "c", nil }, true, 0},
		{"abandoned without a hook", func(*http.Request) (any, error) { return "c", nil }, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := NewListener(registry.NewRegistry(), Config{})
			a := &admissionLedger{}
			l.SetSessionAdmission(a.admit)
			l.OnUpgrade(tc.upgrade)
			reported := 0
			if tc.abandonHook {
				l.OnUpgradeAbandoned(func(any) { reported++ })
			}
			plainGet(t, l)
			waitFor(t, "handler", func() bool { _, r := a.counts(); return r == tc.wantReleased && (r == 1 || reported == 1) })
			time.Sleep(20 * time.Millisecond)
			if admitted, released := a.counts(); admitted != 1 || released != tc.wantReleased {
				t.Fatalf("admitted %d released %d, want 1 and %d", admitted, released, tc.wantReleased)
			}
		})
	}

	t.Run("refused admission", func(t *testing.T) {
		l := NewListener(registry.NewRegistry(), Config{})
		l.SetSessionAdmission((&admissionLedger{refuse: true}).admit)
		called := false
		l.OnUpgrade(func(*http.Request) (any, error) { called = true; return nil, nil })
		s := httptest.NewServer(l.WebSocketHandler())
		defer s.Close()
		_, resp, err := websocket.Dial(context.Background(), "ws"+s.URL[4:], nil)
		if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable || called {
			t.Fatalf("err %v status %v OnUpgrade called %v; want 503 before OnUpgrade", err, resp, called)
		}
	})

	t.Run("connected session", func(t *testing.T) {
		l := NewListener(registry.NewRegistry(), Config{})
		a := &admissionLedger{}
		l.SetSessionAdmission(a.admit)
		connected := make(chan struct{})
		l.OnConnect(func(*Session) { close(connected) })
		s := httptest.NewServer(l.WebSocketHandler())
		defer s.Close()
		c, _, err := websocket.Dial(context.Background(), "ws"+s.URL[4:], nil)
		if err != nil {
			t.Fatal(err)
		}
		<-connected
		c.CloseNow()
		time.Sleep(50 * time.Millisecond)
		// The OnDisconnect owner releases it, not the listener.
		if admitted, released := a.counts(); admitted != 1 || released != 0 {
			t.Fatalf("admitted %d released %d", admitted, released)
		}
	})
}
