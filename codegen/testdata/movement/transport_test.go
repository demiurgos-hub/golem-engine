package server_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
	gc "github.com/demiurgos-hub/golem-engine/golem-go-client"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"movementtest/client"
	"movementtest/server"
)

type polled struct{ *server.SyncedRunner }

func (*polled) BindDirtyHandle(*golem.DirtyHandle) bool { return false }

func config(t *testing.T) golem.ServerConfig {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	return golem.ServerConfig{TickRate: 60, CellSize: 8, Addr: pc.LocalAddr().String(), DevSelfSignedCert: true, Transport: golem.TransportWebTransport, StateUpdateLane: golem.StateUpdateLaneDatagram, SendMovementSamples: true}
}

func start(t *testing.T, s *golem.Server) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	if err := s.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	return ctx
}

type received struct {
	client.MovementUpdate
	x, yaw float32
	secret int32
	size   int
	pose   float64
}

func connect(t *testing.T, ctx context.Context, addr, query string) <-chan received {
	c := client.CreateClient()
	seen := make(chan received, 64)
	var history gc.MovementInterpolator
	var clock gc.PlaybackClock
	c.Entities.OnMovement(func(entity client.SyncedEntity, u client.MovementUpdate) {
		e := entity.(*client.SyncedRunner)
		if e.EntityID() != 1 {
			return
		}
		ms := float64(u.SampleTick) * 1000 / 60
		now := float64(u.BatchTick) * 1000 / 60
		if !clock.Apply(&history, gc.MovementSample{TimeMs: ms, X: float64(e.PosX())}, u.Baseline, now) {
			t.Error("non-monotonic movement", u)
		}
		pose, ok := history.Sample(clock.Advance(now))
		if !ok {
			t.Error("empty playback")
		}
		select {
		case seen <- received{u, e.PosX(), e.Yaw(), e.Secret(), len(e.Padding()), pose.X}:
		case <-ctx.Done():
		}
	})
	if err := c.Connect(ctx, gc.ConnectOptions{Transport: gc.TransportWebTransport, URL: "https://" + addr + "/wt" + query, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Disconnect() })
	return seen
}

func next(t *testing.T, ctx context.Context, seen <-chan received, x float32) received {
	t.Helper()
	var last received
	for {
		select {
		case last = <-seen:
			if last.x == x {
				return last
			}
		case <-ctx.Done():
			t.Fatalf("waiting for x=%g, last %+v", x, last)
		}
	}
}

func TestMovement(t *testing.T) {
	for _, mode := range []string{"direct", "polled", "stream", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			cfg := config(t)
			if mode == "stream" {
				cfg.StateUpdateLane = golem.StateUpdateLaneStream
			}
			cfg.SendMovementSamples = mode != "disabled"
			s, rt := server.NewServer(cfg)
			actor := server.NewSyncedRunner(0, 0, 0, 42, nil, 1)
			var entity golem.Entity = actor
			if mode == "polled" {
				entity = &polled{actor}
			}
			if err := s.CreateEntity(entity); err != nil {
				t.Fatal(err)
			}
			var owner int64
			s.OnConnect(func(sess *golem.Session) {
				if owner == 0 {
					owner = sess.ID
					s.SetOwner(1, owner)
				}
				s.AssignFOI(sess.ID, 1, 16, 2)
			})
			ctx := start(t, s)
			a := connect(t, ctx, cfg.Addr, "?golem_movement=1")
			if u := next(t, ctx, a, 0); !u.Baseline {
				t.Fatal(u)
			}
			b := connect(t, ctx, cfg.Addr, "")
			if u := next(t, ctx, b, 0); u.secret != 0 {
				t.Fatal("private spawn", u)
			}
			if err := s.Post(func(*golem.Server) {
				actor.SetPosition(1, 0)
				actor.SetYaw(90)
				actor.SetSecret(99)
			}); err != nil {
				t.Fatal(err)
			}
			own, other := next(t, ctx, a, 1), next(t, ctx, b, 1)
			if own.yaw != 90 || other.yaw != 90 || own.secret != 99 || other.secret != 0 || other.ChangedMask&8 != 0 {
				t.Fatalf("owner %+v public %+v", own, other)
			}
			if (own.SampleTick != 0) != cfg.SendMovementSamples || (other.SampleTick != 0) != (mode == "stream") || own.Baseline != (own.SampleTick == 0) || other.Baseline != (other.SampleTick == 0) {
				t.Fatal(own, other)
			}
			if own.pose != 0 && own.SampleTick > 0 && own.BatchTick == own.SampleTick && mode != "stream" {
				t.Fatal("first step skipped playback buffer", own)
			}
			if mode != "direct" {
				return
			}
			// A record one to four bytes over the timed budget must recover over
			// the stream without losing the source tick on either client.
			for size := 1167; size <= 1170; size++ {
				x := float32(size - 1165)
				if err := s.Post(func(*golem.Server) {
					actor.SetPosition(x, 0)
					actor.SetPadding(make([]byte, 1100))
					raw, _ := actor.MarshalCompactDeltaMask(17)
					actor.SetPadding(make([]byte, 1100+size-4-len(raw)))
					if raw, err := actor.MarshalCompactDeltaMask(17); err != nil || len(raw)+4 != size {
						t.Error(size, len(raw), err)
					}
				}); err != nil {
					t.Fatal(err)
				}
				for _, ch := range []<-chan received{a, b} {
					if u := next(t, ctx, ch, x); u.SampleTick == 0 || u.size < 1100 {
						t.Fatal(size, u)
					}
				}
			}
			if err := s.Post(func(*golem.Server) { s.SetOwner(1, 0) }); err != nil {
				t.Fatal(err)
			}
			if u := next(t, ctx, a, 5); !u.Baseline || u.secret != 0 || u.SampleTick == 0 {
				t.Fatal("owner refresh", u)
			}
			path := filepath.Join(t.TempDir(), "save")
			if err := <-rt.SaveSnapshotOnTick(path); err != nil {
				t.Fatal(err)
			}
			restored, runtime := server.NewServer(cfg)
			if err := runtime.LoadSnapshot(path); err != nil {
				t.Fatal(err)
			}
			e, ok := restored.Get(1)
			if !ok {
				t.Fatal("missing restored runner")
			}
			if tick, _ := e.(*server.SyncedRunner).Golem_MovementTime(0); tick != 0 {
				t.Fatal("transient tick persisted", tick)
			}
		})
	}
}

func partition(t *testing.T, cfg golem.ServerConfig) *golem.Server {
	root, err := golem.NewPartitionedServer(cfg, golem.PartitionConfig{
		Connect: func(*golem.Session) golem.WorkerID { return 0 },
		Bounds:  golem.Bounds{Min: golem.Point{X: -50, Y: -50}, Max: golem.Point{X: 50, Y: 50}},
		Sites:   []golem.Point{{X: -25}, {X: 25}}, WorkerFOI: 15})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range root.Workers() {
		server.NewWorkerRuntime(w)
	}
	return root
}

func TestDelayedMovementHandoff(t *testing.T) {
	cfg := config(t)
	root := partition(t, cfg)
	a, b := root.Workers()[0], root.Workers()[1]
	actor := server.NewSyncedRunner(1, 0, 0, 0, nil, 1)
	if err := b.CreateEntity(actor); err != nil {
		t.Fatal(err)
	}
	step := func(w *golem.Worker, scheduled, wire uint64) {
		t.Helper()
		if err := w.MovementTestStep(scheduled, wire); err != nil {
			t.Fatal(err)
		}
	}
	check := func(w *golem.Worker, want uint64) {
		t.Helper()
		tick, _ := actor.Golem_MovementTime(0)
		if actor.Server() != w.Server || tick != want {
			t.Fatalf("bound server %p tick %d, want %p tick %d", actor.Server(), tick, w.Server, want)
		}
	}
	step(a, 100, 100)
	step(b, 101, 101)
	b.OnTick(func(_ float64, w *golem.Worker) {
		if w.MovementTick() == 102 {
			actor.SetPosition(-1, 0)
		}
	})
	step(b, 102, 102)
	check(b, 102)
	a.OnArrival(func(e golem.Entity, _ golem.WorkerID) {
		if e == actor {
			actor.SetPosition(-2, 0)
		}
	})
	step(a, 101, 102)
	check(a, 102)
	step(a, 103, 103)
	check(a, 102)
	a.OnTick(func(_ float64, w *golem.Worker) {
		if w.MovementTick() == 104 {
			actor.SetYaw(42)
		}
	})
	step(a, 104, 104)
	check(a, 104)
	if err := a.TeleportOnTick(1, golem.TeleportTarget{Position: p.Vec3{X: 5}}, func(_ *golem.Worker, _ golem.Entity, err error) {
		if err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	step(a, 105, 105)
	step(b, 107, 107)
	check(b, 107)
	cfg.SendMovementSamples = false
	actor.BindServer(golem.NewServer(cfg))
	if tick, _ := actor.Golem_MovementTime(0); tick != 0 {
		t.Fatal("cross-epoch tick", tick)
	}
}

func TestMovementHandoff(t *testing.T) {
	cfg := config(t)
	root := partition(t, cfg)
	a, b := root.Workers()[0], root.Workers()[1]
	actor := server.NewSyncedRunner(1, 0, 0, 0, nil, 1)
	if err := b.CreateEntity(actor); err != nil {
		t.Fatal(err)
	}
	var viewer *server.SyncedRunner
	a.OnConnect(func(sess *golem.Session) {
		avatar := server.NewSyncedRunner(-1, 0, 0, 0, nil, 100+sess.ID)
		if viewer == nil {
			viewer = avatar
		}
		if err := a.SpawnAvatar(sess, avatar, golem.AvatarOptions{FOIRadius: 10}); err != nil {
			t.Error(err)
		}
	})
	arrived := make(chan struct{}, 1)
	a.OnArrival(func(e golem.Entity, _ golem.WorkerID) {
		if e == actor {
			arrived <- struct{}{}
		}
	})
	ctx := start(t, root)
	view := connect(t, ctx, cfg.Addr, "?golem_movement=1")
	next(t, ctx, view, 1)
	move := func(w *golem.Worker, x float32) received {
		if err := w.Post(func(*golem.Server) { actor.SetPosition(x, 0) }); err != nil {
			t.Fatal(err)
		}
		return next(t, ctx, view, x)
	}
	first := move(b, 2)
	late := connect(t, ctx, cfg.Addr, "?golem_movement=1")
	if u := next(t, ctx, late, 2); !u.Baseline || u.SampleTick != first.SampleTick || u.SampleTick == 0 {
		t.Fatal("quiet replica", first, u)
	}
	crossed := move(b, -2)
	if crossed.SampleTick < first.SampleTick {
		t.Fatal(first, crossed)
	}
	select {
	case <-arrived:
	case <-ctx.Done():
		t.Fatal("transfer timeout")
	}
	after := move(a, -3)
	if after.SampleTick <= crossed.SampleTick || after.BatchTick < after.SampleTick {
		t.Fatal("post-transfer", crossed, after)
	}
	if err := a.Post(func(*golem.Server) { viewer.SetPosition(1, 0) }); err != nil {
		t.Fatal(err)
	}
	if refresh := next(t, ctx, view, -3); !refresh.Baseline || refresh.SampleTick != after.SampleTick {
		t.Fatal("viewer handoff", after, refresh)
	}
	if u := move(a, -4); u.SampleTick <= after.SampleTick {
		t.Fatal("stalled after viewer handoff", u)
	}
}
