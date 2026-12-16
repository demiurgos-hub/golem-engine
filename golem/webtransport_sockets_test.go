package golem

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestWebTransportSocketCount(t *testing.T) {
	for _, tt := range []struct {
		name      string
		count     int
		wantLinux int
	}{
		{"automatic", 0, min(4, runtime.GOMAXPROCS(0))},
		{"single", 1, 1},
		{"explicit", 8, 8},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{
				Addr:                    "127.0.0.1:0",
				DevSelfSignedCert:       true,
				WebTransportSocketCount: tt.count,
			})
			if srv.WebTransportSocketStats() != nil {
				t.Fatal("socket stats available before startup")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- srv.Run(ctx) }()
			if err := srv.WaitReady(ctx); err != nil {
				t.Fatalf("WaitReady: %v", err)
			}
			want := 1
			if runtime.GOOS == "linux" {
				want = tt.wantLinux
			}
			if got := len(srv.WebTransportSocketStats()); got != want {
				t.Errorf("bound %d sockets, want %d", got, want)
			}
			cancel()
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("Run: %v", err)
			}
			if srv.WebTransportSocketStats() != nil {
				t.Fatal("socket stats available after shutdown")
			}
		})
	}
}

func TestWebTransportNegativeSocketCountFailsStartup(t *testing.T) {
	srv := NewServer(ServerConfig{
		Addr:                    "127.0.0.1:0",
		DevSelfSignedCert:       true,
		WebTransportSocketCount: -1,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := srv.Run(ctx); err == nil || !strings.Contains(err.Error(), "socket count") {
		t.Fatalf("Run returned %v, want a socket count error", err)
	}
	if err := srv.WaitReady(ctx); err == nil || !strings.Contains(err.Error(), "socket count") {
		t.Fatalf("WaitReady returned %v, want a socket count error", err)
	}
}
