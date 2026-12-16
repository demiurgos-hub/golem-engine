package net

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/quic-go/webtransport-go"
)

func TestWebTransportSocketCount(t *testing.T) {
	for _, count := range []int{-1, 0, 1, 2, 4, 8, 9} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			l := NewListener(registry.NewRegistry(), Config{
				Addr: "127.0.0.1:0", Transport: TransportWebTransport,
				DevSelfSignedCert: true, WebTransportSocketCount: count,
			})
			l.SetWorldSnapshotFunc(func() ([][]byte, error) {
				return [][]byte{[]byte("shared world")}, nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- l.ListenAndServe(ctx) }()
			err := l.WaitReady(ctx)
			if count < 0 || count > 8 || (count > 1 && runtime.GOOS != "linux") {
				if err == nil || ctx.Err() != nil || <-done == nil {
					t.Fatalf("expected startup failure, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			addr := l.boundAddr.Load().(string)
			for range max(2, 3*count) {
				d := &webtransport.Dialer{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // Local test certificate.
				defer d.Close()
				_, s, err := d.Dial(ctx, "https://"+addr+l.config.Path, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer s.CloseWithError(0, "")
				stream, err := s.OpenStreamSync(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := stream.Write(nil); err != nil {
					t.Fatal(err)
				}
				if err := stream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}
				if got, err := readReliableFrame(stream); err != nil || string(got) != "shared world" {
					t.Fatalf("snapshot = %q, err = %v", got, err)
				}
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("listener did not shut down with connected clients")
			}
			pc, err := net.ListenPacket("udp", addr)
			if err != nil {
				t.Fatalf("port still in use: %v", err)
			}
			pc.Close()
		})
	}
}
