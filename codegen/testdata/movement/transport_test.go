package server_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"math"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
	gc "github.com/demiurgos-hub/golem-engine/golem-go-client"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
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
		ms, now := 0.0, 0.0
		if tick, anchored := c.EstimateServerTick(time.Now()); anchored {
			rate := float64(c.ServerTickRate())
			ms, now = float64(u.SampleTick)*1000/rate, tick*1000/rate
		} else if u.SampleTick != 0 {
			t.Error("timed pose without a server clock", u)
		}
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
	for _, mode := range []string{"direct", "polled", "stream", "disabled", "legacy-stream"} {
		t.Run(mode, func(t *testing.T) {
			cfg := config(t)
			if mode == "stream" || mode == "legacy-stream" {
				cfg.StateUpdateLane = golem.StateUpdateLaneStream
			}
			cfg.SendMovementSamples = mode != "disabled" && mode != "legacy-stream"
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
			if mode == "legacy-stream" {
				if err := s.Post(func(*golem.Server) { actor.SetYaw(0) }); err != nil {
					t.Fatal(err)
				}
				if u := next(t, ctx, a, 1); u.yaw != 0 || !u.Baseline || u.ChangedMask != 4 {
					t.Fatal("legacy stream lost yaw presence", u)
				}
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

// Render on a separate cadence from the real transport callbacks. Only copied
// values cross goroutines. The avatar stays on the source as the runner crosses.
func TestMovementPlaybackThroughHandoff(t *testing.T) {
	cfg := config(t)
	root := partition(t, cfg)
	a, b := root.Workers()[0], root.Workers()[1]
	actor := server.NewSyncedRunner(-2, 0, 0, 0, nil, 1)
	if err := a.CreateEntity(actor); err != nil {
		t.Fatal(err)
	}
	a.OnConnect(func(sess *golem.Session) {
		viewer := server.NewSyncedRunner(-1, 0, 0, 0, nil, 100+sess.ID)
		if err := a.SpawnAvatar(sess, viewer, golem.AvatarOptions{FOIRadius: 10}); err != nil {
			t.Error(err)
		}
	})
	var running, arrived atomic.Bool
	b.OnArrival(func(e golem.Entity, _ golem.WorkerID) {
		if e == actor {
			arrived.Store(true)
		}
	})
	for _, w := range root.Workers() {
		w.OnTick(func(_ float64, w *golem.Worker) {
			if e, ok := w.Get(1); ok && e == actor && running.Load() {
				if x, _ := actor.Position(); x < 2 {
					actor.SetPosition(x+0.125, 0)
				}
			}
		})
	}
	ctx := start(t, root)
	c := client.CreateClient()
	updates := make(chan received, 64)
	c.Entities.OnMovement(func(e client.SyncedEntity, u client.MovementUpdate) {
		if e.EntityID() == 1 {
			select {
			case updates <- received{MovementUpdate: u, x: e.(*client.SyncedRunner).PosX()}:
			case <-ctx.Done():
			}
		}
	})
	if err := c.Connect(ctx, gc.ConnectOptions{Transport: gc.TransportWebTransport, URL: "https://" + cfg.Addr + "/wt?golem_movement=1", TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}); err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()
	next(t, ctx, updates, -2)
	var h gc.MovementInterpolator
	clock := gc.PlaybackClock{IntervalMs: 1000.0 / 60}
	clock.Apply(&h, gc.MovementSample{X: -2}, true, 0)
	render := time.NewTicker(time.Second / 120)
	defer render.Stop()
	running.Store(true)
	serverMs := func() float64 {
		tick, ok := c.EstimateServerTick(time.Now())
		if !ok || c.ServerTickRate() != 60 {
			t.Fatal("missing server clock")
		}
		return tick * 1000 / 60
	}
	lastServerMs := serverMs()
	lastMs := clock.Advance(lastServerMs)
	lastX := -2.0
	var movingMs, irregularMs float64
	var lastTick uint64
	var left, right, between, stopped bool
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("playback timeout at tick %d", lastTick)
		case u := <-updates:
			if u.SampleTick == 0 || u.SampleTick < lastTick {
				t.Fatal("sample time", lastTick, u)
			}
			lastTick = u.SampleTick
			stopped = u.x == 2
			before, _ := h.Sample(lastMs)
			s := gc.MovementSample{TimeMs: float64(lastTick) * 1000 / 60, X: float64(u.x), HasVelocity: true}
			if u.x < 2 {
				s.VX = 7.5
			}
			if !clock.Apply(&h, s, u.Baseline, serverMs()) {
				t.Fatal("rejected", u)
			}
			if after, _ := h.Sample(lastMs); math.Abs(before.X-after.X) > 1e-8 {
				t.Fatal("jump at insertion", before, after, u)
			}
		case <-render.C:
			now := serverMs()
			ms := clock.Advance(now)
			pose, ok := h.Sample(ms)
			if !ok || ms < lastMs || math.IsNaN(pose.X) || pose.X < -2.01 || pose.X > 2.4 {
				t.Fatal("invalid render", ms, pose)
			}
			// Compare travel to elapsed server time, independent of the playback
			// clock. Exclude starts, stops and long pauses in the test scheduler.
			if dt := now - lastServerMs; dt > 0 && dt <= 50 && math.Abs(lastX) < 1.75 {
				movingMs += dt
				want := 7.5 * dt / 1000
				if dx := pose.X - lastX; dx < want/4 || dx > 2*want {
					irregularMs += dt
				}
			}
			lastMs, lastServerMs, lastX = ms, now, pose.X
			left = left || pose.X > -1.9 && pose.X < -0.5
			right = right || pose.X > 0.5 && pose.X < 1.9
			between = between || math.Abs(pose.X) < 0.4 && math.Abs(pose.X*8-math.Round(pose.X*8)) > 0.001
			if stopped && math.Abs(pose.X-2) < 1e-5 {
				if !arrived.Load() || !left || !between || !right {
					t.Fatal("missing rendered crossing", arrived.Load(), left, between, right)
				}
				if movingMs < 100 || irregularMs > movingMs/3 {
					t.Fatalf("uneven handoff playback: %.1f ms stalled or jumping in %.1f ms of travel", irregularMs, movingMs)
				}
				return
			}
		}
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

type wrappedPaced struct{ *server.SyncedPaced }
type polledPaced struct{ *server.SyncedPaced }

func (*polledPaced) BindDirtyHandle(*golem.DirtyHandle) bool { return false }

func TestScheduledFlush(t *testing.T) {
	for _, path := range []string{"plain", "stream", "compact", "wrapped", "polled", "untimed"} {
		t.Run(path, func(t *testing.T) {
			cfg := config(t)
			cfg.SendMovementSamples = path != "untimed"
			s, _ := server.NewServer(cfg)
			e := &server.SyncedPaced{}
			e.SetEntityID(3)
			var entity golem.Entity = e
			switch path {
			case "wrapped":
				entity = &wrappedPaced{e}
			case "polled":
				entity = &polledPaced{e}
			}
			if err := s.CreateEntity(entity); err != nil {
				t.Fatal(err)
			}
			var result registry.FlushResult
			clock := func(tick uint64) { s.MovementTestClock(tick) }
			r := s.MovementTestClock(0)
			if _, err := r.FlushAll(); err != nil {
				t.Fatal(err)
			}
			flush := func(tick uint64, want uint64) {
				t.Helper()
				var err error
				var n int
				switch path {
				case "plain":
					result, err = r.FlushAll()
					n = len(result.Deltas)
				case "stream":
					_, _, n, err = r.FlushAllWrappedInto(&result, nil, 1, false, nil, nil, nil)
				default:
					_, _, n, err = r.FlushAllCompactAt(&result, nil, 1100, true, uint32(tick), nil, nil, nil, s.MovementTick())
				}
				if err != nil || (n != 0) != (want != 0) || e.LastFlushMask() != want {
					t.Fatalf("tick %d n %d mask %x want %x err %v", tick, n, e.LastFlushMask(), want, err)
				}
			}
			group := e.Golem_MovementMask()
			clock(1)
			e.SetPosition(1, 2)
			flush(1, 0)
			if x, y := e.Position(); x != 1 || y != 2 {
				t.Fatal("stale simulation", x, y)
			}
			clock(2)
			e.SetHealth(2)
			e.SetYaw(42)
			flush(2, 8)
			got, err := s.MovementTestRetry(entity, 1)
			want, _ := e.MarshalCompactDeltaMask(group)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("incoherent retry %x vs %x %v", got, want, err)
			}
			clock(3)
			flush(3, group)
			if tick, _ := e.Golem_MovementTime(group); tick != sTick(cfg, 2) {
				t.Fatal("incorrect source tick", tick)
			}
			clock(4)
			flush(4, 0)
			clock(5)
			e.SetPosition(7, 2)
			flush(5, 0)
			clock(6)
			flush(6, 1)
			clock(7)
			flush(7, 0)
			clock(8)
			e.ForceMovementSample()
			flush(8, group)
			clock(9)
			e.SetYaw(2)
			flush(9, group&^3)
			clock(10)
			e.SetMovementReplicationRate(90)
			e.SetPosition(8, 2)
			flush(10, 1)
			clock(11)
			e.ResetMovementReplicationRate()
			e.SetPosition(9, 2)
			flush(11, 0)
			clock(12)
			flush(12, 1)
			clock(13)
			e.SetMovementReplicationRate(60)
			e.ForceMovementSample()
			e.ApplyState(e.FullState())
			e.SetPosition(10, 2)
			flush(13, 0)
			clock(14)
			flush(14, 0)
			clock(15)
			flush(15, 1)
		})
	}
}

func sTick(cfg golem.ServerConfig, tick uint64) uint64 {
	if cfg.SendMovementSamples {
		return tick
	}
	return 0
}

func TestMovementStagger(t *testing.T) {
	s, _ := server.NewServer(config(t))
	for _, rate := range []int{1, 10, 15, 20, 24, 30, 59, 60, 120} {
		var totals [60]int
		for tick := 1; tick <= 60; tick++ {
			s.MovementTestClock(uint64(tick))
			count := 0
			for i := range totals {
				if s.MovementSampleDue(int64(i+1), rate) {
					totals[i]++
					count++
				}
			}
			if count != min(rate, 60) {
				t.Fatal(tick, rate, count)
			}
		}
		for _, n := range totals {
			if n != min(rate, 60) {
				t.Fatal(rate, n)
			}
		}
	}
}
