package host

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
)

func liveAdmin(t *testing.T, live func(context.Context) (map[string]string, error), timeout time.Duration) *adminServer {
	t.Helper()
	a, _ := newTestAdmin(t, AdminOptions{Token: testToken, Info: AdminInfo{Name: "live-game", Live: live, LiveTimeout: timeout}}, nil)
	return a
}

func TestAdminInfoReportsLiveFacts(t *testing.T) {
	a := liveAdmin(t, func(context.Context) (map[string]string, error) {
		return map[string]string{"checkpoints": "failing"}, nil
	}, 0)
	info := serveAdmin(t, a, http.MethodGet, "/info", testToken)
	live, _ := info.body["live"].(map[string]any)
	if info.status != http.StatusOK || live["checkpoints"] != "failing" || info.body["live_error"] != nil || info.body["name"] != "live-game" {
		t.Fatalf("/info = %s", info.raw)
	}
	if a.cfg.opts.Info.LiveTimeout != DefaultAdminLiveTimeout {
		t.Fatalf("default live timeout = %s", a.cfg.opts.Info.LiveTimeout)
	}
}

// A Live callback that succeeds with no facts reports "live": {}, so a
// monitor can tell it from a game without the callback.
func TestAdminInfoReportsEmptyLiveFacts(t *testing.T) {
	for name, facts := range map[string]map[string]string{"empty": {}, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			a := liveAdmin(t, func(context.Context) (map[string]string, error) { return facts, nil }, 0)
			info := serveAdmin(t, a, http.MethodGet, "/info", testToken)
			live, ok := info.body["live"].(map[string]any)
			if info.status != http.StatusOK || !ok || len(live) != 0 || info.body["live_error"] != nil {
				t.Fatalf("/info = %s", info.raw)
			}
		})
	}
}

func TestAdminInfoWithoutLiveIsUnchanged(t *testing.T) {
	a, _ := newTestAdmin(t, AdminOptions{Token: testToken}, nil)
	info := serveAdmin(t, a, http.MethodGet, "/info", testToken)
	if _, ok := info.body["live"]; ok {
		t.Fatalf("/info has live without a Live callback: %s", info.raw)
	}
	if _, ok := info.body["live_error"]; ok {
		t.Fatalf("/info has live_error without a Live callback: %s", info.raw)
	}
}

func TestAdminInfoReportsLiveFailures(t *testing.T) {
	for name, live := range map[string]func(context.Context) (map[string]string, error){
		"error": func(context.Context) (map[string]string, error) { return nil, errors.New("account service down") },
		"panic": func(context.Context) (map[string]string, error) { panic("game bug") },
	} {
		t.Run(name, func(t *testing.T) {
			info := serveAdmin(t, liveAdmin(t, live, 0), http.MethodGet, "/info", testToken)
			msg, _ := info.body["live_error"].(string)
			if info.status != http.StatusOK || msg == "" || info.body["live"] != nil || info.body["name"] != "live-game" {
				t.Fatalf("/info = %s", info.raw)
			}
		})
	}
}

// TestAdminInfoSurvivesAStuckGame gives /info a Live callback that ignores
// its context: the endpoint answers after the timeout, does not call Live
// again while it is stuck, and reports live facts once it returns.
func TestAdminInfoSurvivesAStuckGame(t *testing.T) {
	release := make(chan struct{})
	calls := 0
	a := liveAdmin(t, func(context.Context) (map[string]string, error) {
		calls++
		if calls == 1 {
			<-release
		}
		return map[string]string{"call": "later"}, nil
	}, 30*time.Millisecond)
	start := time.Now()
	info := serveAdmin(t, a, http.MethodGet, "/info", testToken)
	if msg, _ := info.body["live_error"].(string); info.status != http.StatusOK || msg != "timed out after 30ms" {
		t.Fatalf("stuck /info = %s", info.raw)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stuck /info took %s", elapsed)
	}
	info = serveAdmin(t, a, http.MethodGet, "/info", testToken)
	if msg, _ := info.body["live_error"].(string); msg != "the previous live info call has not returned" {
		t.Fatalf("second /info = %s", info.raw)
	}
	close(release)
	waitFor(t, "stuck call returned", func() bool { return !a.liveRunning.Load() })
	info = serveAdmin(t, a, http.MethodGet, "/info", testToken)
	if live, _ := info.body["live"].(map[string]any); live["call"] != "later" || calls != 2 {
		t.Fatalf("/info after the call returned = %s (calls %d)", info.raw, calls)
	}
}

// TestRunGameReportsLiveInfo reaches Live through GameOptions, which the
// generated HostOptions aliases.
func TestRunGameReportsLiveInfo(t *testing.T) {
	clearGameEnv(t)
	t.Setenv(EnvAdminAddr, "127.0.0.1:0")
	srv := newTestServer()
	opts := GameOptions{Admin: AdminOptions{Info: AdminInfo{Live: func(ctx context.Context) (map[string]string, error) {
		// Read island state on the tick goroutine, within the deadline.
		done := make(chan string, 1)
		if err := srv.Post(func(*golem.Server) { done <- "ok" }); err != nil {
			return nil, err
		}
		select {
		case v := <-done:
			return map[string]string{"tick_read": v}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}}}
	h := startGame(t, srv, saveOnlyBindings(srv, "fp"), opts)
	waitReady(t, h.adminURL)
	info := adminDo(t, http.MethodGet, h.adminURL+"/info", "", nil)
	if live, _ := info.body["live"].(map[string]any); live["tick_read"] != "ok" {
		t.Fatalf("/info = %s", info.raw)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("RunGame = %v", err)
	}
}
