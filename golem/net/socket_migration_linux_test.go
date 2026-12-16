//go:build linux && !android

package net

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/quic-go/testutils/rebind"
	"github.com/demiurgos-hub/webtransport-go"
)

func TestWebTransportSocketPortInUse(t *testing.T) {
	config := Config{
		Transport: TransportWebTransport, Addr: "127.0.0.1:0",
		DevSelfSignedCert: true, WebTransportSocketCount: 2,
	}
	owner := NewListener(registry.NewRegistry(), config)
	startIntegratedWebTransportListener(t, owner)
	config.Addr = owner.boundAddr.Load().(string)
	other := NewListener(registry.NewRegistry(), config)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := other.ListenAndServe(ctx); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("ListenAndServe = %v, want address in use", err)
	}
	if err := other.WaitReady(ctx); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("WaitReady = %v, want address in use", err)
	}
	if stats := other.WebTransportSocketStats(); stats != nil {
		t.Fatalf("failed listener published socket stats: %v", stats)
	}
}

func TestWebTransportSocketMigration(t *testing.T) {
	l := NewListener(registry.NewRegistry(), Config{Transport: TransportWebTransport, Addr: "127.0.0.1:0", DevSelfSignedCert: true, WebTransportSocketCount: 2})
	var connects, disconnects atomic.Int32
	l.OnConnect(func(*Session) { connects.Add(1) })
	l.OnDisconnect(func(*Session) { disconnects.Add(1) })
	l.OnMessage(func(s *Session, b []byte) {
		if err := l.Send(s.ID, []byte(fmt.Sprintf("state:%d:%s", s.ID, b))); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	done := make(chan error, 1)
	go func() { done <- l.ListenAndServe(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("listener shutdown timed out")
		}
	}()
	if err := l.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	addr, err := net.ResolveUDPAddr("udp4", l.boundAddr.Load().(string))
	if err != nil {
		t.Fatal(err)
	}
	if len(l.WebTransportSocketStats()) != 2 {
		t.Fatal("expected 2 UDP readers")
	}
	relay := rebind.New(t, addr, func() [2]uint64 {
		s := l.WebTransportSocketStats()
		return [2]uint64{s[0].ReceivedPackets, s[1].ReceivedPackets}
	})
	start := l.WebTransportSocketStats()
	d := &webtransport.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // Loopback test certificate.
	defer d.Close()
	_, session, err := d.Dial(ctx, "https://"+relay.Addr().String()+"/wt", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.CloseWithError(0, "")
	stream, err := session.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	deadline, _ := ctx.Deadline()
	if err := stream.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if _, err = stream.Write(nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "one player", func() bool { return len(l.SessionIDs()) == 1 })
	ids := l.SessionIDs()
	exchange := func(cmd string) {
		t.Helper()
		if err := writeReliableFrame(stream, []byte(cmd)); err != nil {
			t.Fatal(err)
		}
		reply, err := readReliableFrame(stream)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("state:%d:%s", ids[0], cmd)
		if string(reply) != want {
			t.Fatalf("got %q, want %q", reply, want)
		}
	}
	exchange("before")
	before := l.WebTransportSocketStats()
	if before[0].ReceivedPackets <= start[0].ReceivedPackets || before[1].ReceivedPackets != start[1].ReceivedPackets {
		t.Fatal("handshake did not use the first reader")
	}
	relay.Switch()
	for i := range 5 {
		exchange(fmt.Sprintf("after-%d", i))
	}
	after := l.WebTransportSocketStats()
	if after[1].ReceivedPackets <= before[1].ReceivedPackets || after[0].SentPackets <= before[0].SentPackets || after[1].SentPackets != 0 {
		t.Fatalf("unexpected socket traffic before=%+v after=%+v", before, after)
	}
	if !slices.Equal(ids, l.SessionIDs()) || connects.Load() != 1 || disconnects.Load() != 0 {
		t.Fatal("Golem reconnected during migration")
	}
}
