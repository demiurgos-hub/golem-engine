package golem

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWireTickPublication(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		s := NewServer(ServerConfig{SendServerTicks: enabled})
		w := s.Worker()
		s.tick = 41 // e.g. restored state, before any network publication
		if s.WireTick() != 0 || w.WireTick() != 0 {
			t.Fatal("unpublished simulation tick visible")
		}
		s.OnTickStart(func(tick uint64) {
			var want uint64
			if enabled {
				want = tick
			}
			if s.WireTick() != want || w.WireTick() != want {
				t.Fatalf("enabled=%t tick=%d, server=%d worker=%d", enabled, tick, s.WireTick(), w.WireTick())
			}
		})
		driveWorker(t, w)
		driveWorker(t, w)
		s.listener.SetTickStamp(0, nil)
		if s.WireTick() != 0 {
			t.Fatal("cleared stamp visible")
		}

		root, err := NewPartitionedServer(ServerConfig{CellSize: 8, SendServerTicks: enabled}, threeRegions())
		if err != nil {
			t.Fatal(err)
		}
		driveWorker(t, root.Workers()[0])
		if root.WireTick() != 0 || root.Workers()[0].WireTick() != 0 {
			t.Fatal("local step changed the shared clock")
		}
		root.tick = 57
		root.beginServerTick()
		var want uint64
		if enabled {
			want = 57
		}
		for _, local := range root.Workers() {
			if root.WireTick() != want || local.WireTick() != want || local.Server.WireTick() != want {
				t.Fatalf("Worker %d did not share root stamp %d", local.ID(), want)
			}
		}
	}
}

func TestWireTickAcrossDelayedWorkerHandoff(t *testing.T) {
	cfg := ServerConfig{TickRate: 50, CellSize: 8, Transport: TransportWebSocket, StateUpdateLane: StateUpdateLaneStream, SendServerTicks: true}
	root, err := NewPartitionedServer(cfg, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	src, dst := root.Workers()[0], root.Workers()[1]
	type sample struct{ before, after uint64 }
	samples := make(chan sample, 2)
	send := func(w *Worker) {
		id, _ := w.Owner(1)
		before := w.WireTick()
		if err := w.SendServerEvent(id, EventStream, []byte{byte(w.ID())}); err != nil {
			t.Error(err)
		}
		samples <- sample{before, root.WireTick()}
	}
	paused := make(chan uint64, 1)
	resume := make(chan struct{})
	src.OnConnect(func(s *Session) {
		if err := src.SpawnAvatar(s, person(1, -100), AvatarOptions{FOIRadius: 10}); err != nil {
			t.Error(err)
			return
		}
		paused <- src.Tick()
		select {
		case <-ctx.Done():
			return
		case <-resume:
		}
		send(src)
		src.Teleport(1, TeleportTarget{}) // the origin belongs to dst
		src.publishDepartures()
	})
	dst.OnArrival(func(Entity, WorkerID) { send(dst) })
	httpSrv := httptest.NewServer(root.Handler())
	defer httpSrv.Close()
	done := make(chan error, 1)
	go func() { done <- root.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	conn := mustDialGameClient(t, "ws"+httpSrv.URL[4:])
	defer conn.CloseNow()
	select {
	case tick := <-paused:
		for src.WireTick() < tick+4 || dst.TickStats().Tick < tick+2 {
			if ctx.Err() != nil {
				t.Fatal("clock or peer stalled with the source Worker")
			}
			time.Sleep(time.Millisecond)
		}
		close(resume)
	case <-ctx.Done():
		t.Fatal("no connect")
	}

	var stamp uint64
	for seen := 0; seen < 2; {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		fields, payloads := serverMessageFields(t, msg)
		for i, field := range fields {
			switch field {
			case serverMessageServerTickField:
				tick, rate := decodeTestServerTick(t, payloads[i])
				if tick <= stamp || int(rate) != cfg.TickRate {
					t.Fatalf("tick %d at %d Hz after %d", tick, rate, stamp)
				}
				stamp = tick
			case serverMessageEventField:
				// Publication may race the enqueue, so bound the stamp by
				// reads immediately before and after the synchronous send.
				s := <-samples
				if int(payloads[i][0]) != seen || stamp == 0 || stamp < s.before || stamp > s.after {
					t.Fatalf("event %v stamp %d, want Worker %d in %+v", payloads[i], stamp, seen, s)
				}
				seen++
			}
		}
	}
}
