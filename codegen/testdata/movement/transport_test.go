package server_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
	gc "github.com/demiurgos-hub/golem-engine/golem-go-client"
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	collisioncp "github.com/demiurgos-hub/golem-engine/golem/collision/cp"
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
	client.MovementFrame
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
	c.Entities.OnMovementFrame(func(entity client.SyncedEntity, u client.MovementFrame) {
		e := entity.(*client.SyncedRunner)
		if e.EntityID() != 1 {
			return
		}
		rate, now := 60.0, 0.0
		if tick, anchored := c.EstimateServerTick(time.Now()); anchored {
			rate = float64(c.ServerTickRate())
			now = tick * 1000 / rate
		} else if u.SampleTick != 0 {
			t.Error("timed pose without a server clock", u)
		}
		if !clock.ApplyFrame(&history, u, rate, now) {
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
			a := connect(t, ctx, cfg.Addr, "")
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
			if (own.SampleTick != 0) != cfg.SendMovementSamples || (other.SampleTick != 0) != cfg.SendMovementSamples || own.Baseline != (own.SampleTick == 0) || other.Baseline != (other.SampleTick == 0) {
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
	c.Entities.OnMovementFrame(func(e client.SyncedEntity, u client.MovementFrame) {
		if e.EntityID() == 1 {
			select {
			case updates <- received{MovementFrame: u, x: e.(*client.SyncedRunner).PosX()}:
			case <-ctx.Done():
			}
		}
	})
	if err := c.Connect(ctx, gc.ConnectOptions{Transport: gc.TransportWebTransport, URL: "https://" + cfg.Addr + "/wt", TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}); err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()
	next(t, ctx, updates, -2)
	var h gc.MovementInterpolator
	clock := gc.PlaybackClock{IntervalMs: 1000.0 / 60}
	clock.ApplyFrame(&h, gc.MovementFrame{HasPosition: true, Pose: gc.MovementSample{X: -2}}, 60, 0)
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
			u.Pose = s
			if !clock.ApplyFrame(&h, u.MovementFrame, 60, serverMs()) {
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
	view := connect(t, ctx, cfg.Addr, "")
	next(t, ctx, view, 1)
	move := func(w *golem.Worker, x float32) received {
		if err := w.Post(func(*golem.Server) { actor.SetPosition(x, 0) }); err != nil {
			t.Fatal(err)
		}
		return next(t, ctx, view, x)
	}
	first := move(b, 2)
	late := connect(t, ctx, cfg.Addr, "")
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
			axis, err := s.MovementTestRetry(entity, 1)
			one, _ := e.MarshalCompactDeltaMask(1)
			if err != nil || !bytes.Equal(axis, one) {
				t.Fatalf("ordinary position change expanded %x vs %x: %v", axis, one, err)
			}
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
	for _, stride := range []int{1, 2, 3, 4} {
		for _, rate := range []int{1, 10, 15, 20, 24, 30, 59, 60, 120} {
			var totals, last [2048]int
			hz := min(rate, 60)
			for tick := 1; tick <= 120; tick++ {
				s.MovementTestClock(uint64(tick))
				count := 0
				for i := range totals {
					if s.MovementSampleDue(int64(1+stride*i), rate) {
						if gap := tick - last[i]; last[i] != 0 && (gap < 60/hz || gap > (60+hz-1)/hz) {
							t.Fatal(gap, rate)
						}
						last[i] = tick
						totals[i]++
						count++
					}
				}
				avg := float64(len(totals)*hz) / 60
				if hz >= 10 && math.Abs(float64(count)-avg) > 4*math.Sqrt(avg*(1-float64(hz)/60)) {
					t.Fatal(tick, rate, stride, count)
				}
			}
			for _, n := range totals {
				if n != 2*hz {
					t.Fatal(rate, n)
				}
			}
		}
	}
}

func TestOrderedSnap(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		cfg := config(t)
		s, _ := server.NewServer(cfg)
		e := &server.SyncedPaced{}
		e.SetEntityID(3)
		var entity golem.Entity = e
		if wrapped {
			entity = &wrappedPaced{e}
		}
		if err := s.CreateEntity(entity); err != nil {
			t.Fatal(err)
		}
		a, b := s.MovementTestPeer(1), s.MovementTestPeer(2)
		step := func(tick uint64, move func(), packets int, stream, marker bool) uint64 {
			t.Helper()
			s.MovementTestClock(tick)
			move()
			if err := s.MovementTestFlush(); err != nil {
				t.Fatal(err)
			}
			var lost uint64
			for _, p := range []*golem.Session{a, b} {
				n, l, m, tok := s.MovementTestDrain(p)
				if n != packets || (l > 0) != stream || m != marker {
					t.Fatalf("wrapped %v tick %d packets %d stream %d marker %t", wrapped, tick, n, l, m)
				}
				if p == a {
					lost = tok
				}
			}
			return lost
		}
		step(1, func() {}, 0, true, false)
		step(2, func() { e.SetPosition(1, 0) }, 0, false, false)
		old := step(3, func() {}, 1, false, false)
		step(4, func() { e.SetPosition(5, 0); e.ResetMovementInterpolation(); e.SetSecret([]byte{7}) }, 0, true, true)
		if meta := e.Golem_MovementBaseline(); meta.Tick != 4 || meta.Reset == 0 {
			t.Fatal("lost reset time or ID", meta)
		}
		s.MovementTestAck(a.ID, old)
		step(5, func() { e.SetPosition(6, 0); e.ForceMovementSample() }, 0, true, false)
		step(6, func() { e.ResetMovementInterpolation() }, 0, true, false)
		for _, p := range []*golem.Session{a, b} {
			s.MovementTestAck(p.ID, 0)
		}
		step(7, func() { e.ForceMovementSample() }, 0, true, true)
		for _, p := range []*golem.Session{a, b} {
			s.MovementTestAck(p.ID, 0)
		}
		lost := step(8, func() { e.ForceMovementSample() }, 1, false, false)
		s.MovementTestAck(a.ID, lost)
		s.MovementTestClock(9)
		if err := s.MovementTestFlush(); err != nil {
			t.Fatal(err)
		}
		if n, _, _, _ := s.MovementTestDrain(a); n != 1 {
			t.Fatal("lost quiet final pose", n)
		}
		if n, _, _, _ := s.MovementTestDrain(b); n != 0 {
			t.Fatal("cross-recipient retry", n)
		}
	}
}

func TestSnapPlayback(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		cfg := config(t)
		cfg.StateUpdateLane = lane
		s, _ := server.NewServer(cfg)
		e := &server.SyncedPaced{}
		e.SetEntityID(3)
		if err := s.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		s.OnConnect(func(sess *golem.Session) { s.AssignFOI(sess.ID, 3, 16, 2) })
		ctx := start(t, s)
		c := client.CreateClient()
		seen := make(chan received, 16)
		c.Entities.OnMovementFrame(func(ent client.SyncedEntity, u client.MovementFrame) {
			actor := ent.(*client.SyncedPaced)
			if len(actor.Secret()) != 0 {
				t.Error("private data leaked")
			}
			seen <- received{MovementFrame: u, x: actor.PosX(), yaw: actor.Yaw()}
		})
		if err := c.Connect(ctx, gc.ConnectOptions{Transport: gc.TransportWebTransport, URL: "https://" + cfg.Addr + "/wt", TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}); err != nil {
			t.Fatal(err)
		}
		next(t, ctx, seen, 0)
		for i := 1; i <= 3; i++ {
			x := float32(i)
			if err := s.Post(func(*golem.Server) {
				e.SetPosition(x, 0)
				e.SetYaw(10 * x)
				if x == 2 {
					e.SetSecret([]byte{1})
					e.ResetMovementInterpolation()
				} else {
					e.ForceMovementSample()
				}
			}); err != nil {
				t.Fatal(err)
			}
			u := next(t, ctx, seen, x)
			if (u.SampleTick == 0) != (x == 2) || u.yaw != 10*x || u.Baseline != (x == 2) {
				t.Fatalf("%s x=%v %+v", lane, x, u)
			}
		}
		c.Disconnect()
	}
}

func TestScheduledWorker(t *testing.T) {
	root := partition(t, config(t))
	a, b := root.Workers()[0], root.Workers()[1]
	e := &server.SyncedPaced{}
	e.ApplyState(&server.PacedState{EntityId: 3, PosX: -1})
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	step := func(w *golem.Worker, tick uint64) {
		t.Helper()
		if err := w.MovementTestStep(tick, tick); err != nil {
			t.Fatal(err)
		}
	}
	a.OnTick(func(_ float64, w *golem.Worker) {
		switch w.MovementTick() {
		case 2, 4, 5, 7, 8, 10:
			e.SetPosition(-float32(w.MovementTick()), 0)
		case 9:
			e.ResetMovementInterpolation()
		}
	})
	for tick := uint64(1); tick <= 10; tick++ {
		step(a, tick)
		// Let the inbox coalesce a scheduled pose and then a reset.
		if tick == 6 || tick == 9 {
			continue
		}
		step(b, tick)
		view, ok := b.Replica(3)
		if !ok {
			t.Fatal("missing", tick)
		}
		x, _ := e.Position()
		if view.Position.X != float64(x) {
			t.Fatal("stale live replica", tick, x, view)
		}
		seq, incremental, state := b.MovementTestReplica(3)
		want := uint64(1) + tick/3
		if seq != want || tick >= 3 && tick < 9 && !incremental {
			t.Fatalf("tick %d client publication %d incremental %t", tick, seq, incremental)
		}
		if tick == 10 {
			raw, _ := registry.ReplicationFull(e, true)
			if incremental || !bytes.Equal(state, raw) {
				t.Fatalf("missed snap: %x vs %x", state, raw)
			}
		}
	}
}

func TestGroupTeleportSchedule(t *testing.T) {
	root := partition(t, config(t))
	a, b := root.Workers()[0], root.Workers()[1]
	actors := []*server.SyncedPaced{{}, {}}
	for i, e := range actors {
		e.ApplyState(&server.PacedState{EntityId: int64(i + 1), PosX: float32(-3 - i)})
		e.SetMovementReplicationRate(60)
		if err := a.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	step := func(w *golem.Worker, tick uint64) {
		t.Helper()
		if err := w.MovementTestStep(tick, tick); err != nil {
			t.Fatal(err)
		}
	}
	step(a, 1)
	step(b, 1)
	if err := <-a.Teleport(1, golem.TeleportTarget{Position: p.Vec3{X: 1000}}); err == nil {
		t.Fatal("accepted invalid target")
	}
	step(a, 2)
	for _, e := range actors {
		if _, r, _ := e.Golem_MovementPublication(); r != 0 {
			t.Fatal("rejected teleport reset")
		}
	}
	done := a.Teleport(1, golem.TeleportTarget{Position: p.Vec3{X: 4}})
	step(a, 3)
	step(b, 3)
	for _, e := range actors {
		if _, r, snap := e.Golem_MovementPublication(); r == 0 || !snap {
			t.Fatal("missing reset on landing", e.EntityID(), r)
		}
		e.SetYaw(4)
	}
	step(a, 4)
	step(b, 4)
	for _, e := range actors {
		if tick, _ := e.Golem_MovementTime(0); tick == 0 {
			t.Fatal("second snap after landing", e.EntityID())
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("incomplete transfer")
	}
	for _, e := range actors {
		if _, r, _ := e.Golem_MovementPublication(); r == 0 || e.Server() != b.Server {
			t.Fatal("missing transferred reset", e.EntityID(), r)
		}
	}
	for tick := uint64(5); tick < 8; tick++ {
		for _, e := range actors {
			e.SetYaw(float32(tick))
		}
		step(b, tick)
		for _, e := range actors {
			if e.LastFlushMask() == 0 {
				t.Fatal("lost override", tick, e.EntityID())
			}
		}
	}
}

func TestPacedCrossingKeepsTime(t *testing.T) {
	root := partition(t, config(t))
	a, b := root.Workers()[0], root.Workers()[1]
	e := &server.SyncedPaced{}
	e.ApplyState(&server.PacedState{EntityId: 3, PosX: -2})
	e.SetMovementReplicationRate(1)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	a.OnTick(func(_ float64, w *golem.Worker) {
		if w.MovementTick() == 2 {
			e.SetPosition(2, 0)
		}
	})
	for tick := uint64(1); tick <= 5; tick++ {
		for _, w := range []*golem.Worker{a, b} {
			if err := w.MovementTestStep(tick, tick); err != nil {
				t.Fatal(err)
			}
		}
	}
	_, reset, snap := e.Golem_MovementPublication()
	if tick, _ := e.Golem_MovementTime(0); tick != 2 || e.Server() != b.Server || snap || reset != 0 {
		t.Fatal("crossing changed sample history", tick, e.Server(), snap, reset)
	}
}

func TestRecoveryIsRecipientLocal(t *testing.T) {
	s, _ := server.NewServer(config(t))
	e := &server.SyncedPaced{}
	e.SetEntityID(3)
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	a, b := s.MovementTestPeer(1), s.MovementTestPeer(2)
	step := func(tick uint64, move func()) (int, int, uint64) {
		t.Helper()
		s.MovementTestClock(tick)
		move()
		if err := s.MovementTestFlush(); err != nil {
			t.Fatal(err)
		}
		x, lx, _, _ := s.MovementTestTraffic(a)
		y, ly, _, token := s.MovementTestTraffic(b)
		if tick == 4 && lx <= ly {
			t.Fatal("only the unacknowledged client should receive an early pose", lx, ly)
		}
		return x, y, token
	}
	step(1, func() {})
	_, _, token := step(3, func() { e.SetPosition(1, 0) })
	s.MovementTestDelivered(b.ID, token)
	x, y, _ := step(4, func() { e.SetYaw(42); e.SetHealth(2) })
	if x != 1 || y != 1 || e.LastFlushMask() != 8 {
		t.Fatal("unexpected health flush", x, y, e.LastFlushMask())
	}
	x, y, _ = step(6, func() {})
	if x != 1 || y != 1 || e.LastFlushMask() != 4 {
		t.Fatal("scheduled yaw consumed by recovery", x, y, e.LastFlushMask())
	}
}

func TestConcurrentMovementAndHealth(t *testing.T) {
	s, _ := server.NewServer(config(t))
	e := &server.SyncedPaced{}
	e.SetEntityID(3)
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	r := s.MovementTestClock(0)
	if _, err := r.FlushAll(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= 2000; i++ {
			e.SetHealth(int32(i))
		}
	}()
	var lastHealth int32
	for i := 1; i <= 600; i++ {
		s.MovementTestClock(uint64(i))
		e.SetPosition(float32(i), 0)
		d := e.FlushDelta()
		if (d != nil && d.PosX != nil) != (i%3 == 0) {
			t.Fatal("wrong cadence", i, d)
		}
		if d != nil && d.Health != nil {
			lastHealth = *d.Health
		}
	}
	<-done
	if d := e.FlushDelta(); d != nil && d.Health != nil {
		lastHealth = *d.Health
	}
	if lastHealth != 2000 {
		t.Fatal("lost health", lastHealth)
	}
}

func TestQuietBroadcastRetry(t *testing.T) {
	cfg := config(t)
	cfg.CellSize = 0
	s, _ := server.NewServer(cfg)
	e := &server.SyncedPlainMover{}
	e.SetEntityID(3)
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	peer := s.MovementTestPeer(1)
	step := func(tick uint64, packets int) uint64 {
		t.Helper()
		s.MovementTestClock(tick)
		if err := s.MovementTestFlush(); err != nil {
			t.Fatal(err)
		}
		n, _, _, token := s.MovementTestDrain(peer)
		if n != packets {
			t.Fatalf("tick %d sent %d packets, wanted %d", tick, n, packets)
		}
		return token
	}
	step(1, 0)
	e.SetPosition(10, 10)
	step(2, 0)
	token := step(3, 1)
	s.MovementTestAck(peer.ID, token)
	retry := step(4, 1)
	s.MovementTestDelivered(peer.ID, retry)
	step(5, 0)
	step(6, 0)
}

func TestMovementSpawnAndReencode(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		s, _ := server.NewServer(config(t))
		e := &server.SyncedPaced{}
		e.SetEntityID(3)
		var entity golem.Entity = e
		if wrapped {
			entity = &wrappedPaced{e}
		}
		if err := s.CreateEntity(entity); err != nil {
			t.Fatal(err)
		}
		r := s.MovementTestClock(1)
		e.SetPosition(2, 0)
		e.ResetMovementInterpolation()
		persistent, _ := entity.FullUpdate()
		raw, err := registry.ReplicationFull(entity, false)
		var stored, wire client.EntityUpdate
		if err != nil || stored.Unmarshal(persistent) != nil || wire.Unmarshal(raw) != nil ||
			stored.MovementReset != 0 || stored.MovementTick != 0 || wire.MovementTick != 1 || wire.MovementReset == 0 {
			t.Fatal("snapshot or baseline metadata", stored, wire, err)
		}
		result, err := r.FlushAll()
		if err != nil || len(result.Spawns) != 1 || !bytes.Equal(result.Spawns[0], raw) {
			t.Fatal(result, err)
		}
		seq, reset, snap := e.Golem_MovementPublication()
		if seq != 2 || reset == 0 || !snap {
			t.Fatal(seq, reset, snap)
		}
		s.MovementTestClock(2)
		e.SetPosition(3, 0)
		if result, err = r.FlushAll(); err != nil || len(result.Deltas) != 0 {
			t.Fatal("duplicate snap", result, err)
		}
		s.MovementTestClock(3)
		if result, err = r.FlushAll(); err != nil || len(result.Deltas) != 1 || e.LastFlushMask() != 1 {
			t.Fatal("scheduled axis", result, err)
		}
		e.SetYaw(42)
		for _, compact := range []bool{true, false} {
			data, fields, tick, err := s.MovementTestEncoding(entity, 1, compact)
			expected, _ := e.MarshalDeltaMask(7)
			if compact {
				expected, _ = e.MarshalCompactDeltaMask(7)
			}
			if err != nil || fields != 7 || tick != 3 || !bytes.Equal(data, expected) {
				t.Fatal("incoherent re-encoding", data, expected, fields, tick, err)
			}
		}
		s.MovementTestClock(6)
		if result, err = r.FlushAll(); err != nil || len(result.Deltas) != 1 || e.LastFlushMask() != 4 {
			t.Fatal("pending yaw consumed", result, err)
		}
	}
}

func TestMovementRetainedView(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		for _, freeze := range []bool{false, true} {
			cfg := config(t)
			cfg.StateUpdateLane = lane
			s, _ := server.NewServer(cfg)
			e := &server.SyncedPaced{}
			e.SetEntityID(3)
			if err := s.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			a, b := s.MovementTestPeer(1), s.MovementTestPeer(2)
			step := func(tick uint64, fn func()) (int, int) {
				t.Helper()
				s.MovementTestClock(tick)
				fn()
				if err := s.MovementTestFlush(); err != nil {
					t.Fatal(err)
				}
				_, x, m, _ := s.MovementTestDrain(a)
				if m {
					s.MovementTestAck(a.ID, 0)
				}
				_, y, m, _ := s.MovementTestDrain(b)
				if m {
					s.MovementTestAck(b.ID, 0)
				}
				return x, y
			}
			step(1, func() {})
			if freeze {
				s.AssignFOI(1, 999, 16, 2)
			} else {
				s.RemoveFOI(1)
			}
			if x, y := step(2, func() { e.SetPosition(5, 0); e.ResetMovementInterpolation() }); x != 0 || y == 0 {
				t.Fatal("reset delivery", freeze, lane, x, y)
			}
			step(3, func() { e.SetPosition(6, 0) })
			x, y := step(4, func() { s.AssignFOI(1, 3, 16, 2) })
			if x == 0 || y != 0 {
				t.Fatal("missed recovery", freeze, lane, x, y)
			}
			step(5, func() { s.AssignFOI(1, 999, 16, 2) })
			if x, _ := step(6, func() { s.AssignFOI(1, 3, 16, 2) }); x != 0 {
				t.Fatal("repeated snap", x)
			}
			if x, y := step(7, func() { s.DeleteEntity(3) }); x == 0 || y == 0 {
				t.Fatal("missing removal")
			}
		}
	}
}

func TestMovementThawKeepsCompactPass(t *testing.T) {
	for _, paced := range []bool{false, true} {
		s, _ := server.NewServer(config(t))
		e := &server.SyncedPaced{}
		e.SetEntityID(3)
		var entity golem.Entity = server.NewSyncedRunner(0, 0, 0, 0, nil, 3)
		if paced {
			entity = e
		}
		if err := s.CreateEntity(entity); err != nil {
			t.Fatal(err)
		}
		a, b := s.MovementTestPeer(1), s.MovementTestPeer(2)
		for i, anchor := range []int64{3, 999, 3} {
			s.MovementTestClock(uint64(i + 1))
			s.AssignFOI(1, anchor, 16, 2)
			if paced && i == 0 {
				e.ResetMovementInterpolation()
			}
			before := s.MovementTestCompactPass()
			if err := s.MovementTestFlush(); err != nil {
				t.Fatal(err)
			}
			if s.MovementTestCompactPass() == before {
				t.Fatal("one resuming viewer disabled compact replication", paced, i)
			}
			s.MovementTestDrain(a)
			s.MovementTestDrain(b)
		}
	}
}

func TestMovementLostBeforeFreeze(t *testing.T) {
	for _, callback := range []bool{false, true} {
		s, _ := server.NewServer(config(t))
		if callback {
			s.OnUpdates(func([][]byte) {})
		}
		e := &server.SyncedPaced{}
		e.SetEntityID(3)
		if err := s.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		peer := s.MovementTestPeer(1)
		var lost uint64
		for tick := uint64(1); tick <= 7; tick++ {
			s.MovementTestClock(tick)
			switch tick {
			case 3:
				e.SetPosition(1, 0)
			case 4:
				s.AssignFOI(1, 999, 16, 2)
				e.SetPosition(8, 0)
				e.ResetMovementInterpolation()
			case 5:
				s.MovementTestAck(1, lost)
			case 6:
				s.AssignFOI(1, 3, 16, 2)
			}
			if err := s.MovementTestFlush(); err != nil {
				t.Fatal(err)
			}
			n, stream, marker, token := s.MovementTestDrain(peer)
			switch tick {
			case 3:
				if n != 1 || token == 0 {
					t.Fatal("missing original packet")
				}
				lost = token
			case 4, 5, 7:
				if n != 0 || stream != 0 {
					t.Fatalf("unexpected delivery on tick %d: %d packets, %d stream bytes", tick, n, stream)
				}
			case 6:
				if n != 0 || !marker {
					t.Fatal("missing ordered recovery on thaw")
				}
				s.MovementTestAck(1, 0)
			}
		}
	}
}

func TestMovementChipmunk(t *testing.T) {
	s, _ := server.NewServer(config(t))
	b := collisioncp.New()
	s.SetCollisionBackend(b)
	e := &server.SyncedPaced{}
	e.SetEntityID(3)
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	b.AddDynamic(3, collision.Circle{R: 1}, 1, 1, false, 1, 1, 0, 0)
	r := s.MovementTestClock(1)
	if _, err := r.FlushAll(); err != nil {
		t.Fatal(err)
	}
	b.TeleportBody(3, 5, 0)
	if err := b.TryTeleportBody(3, 10, 0); err != nil {
		t.Fatal(err)
	}
	if err := b.TryTeleportBody(3, math.NaN(), 0); err == nil {
		t.Fatal("invalid target")
	}
	if d, err := r.FlushAll(); err != nil || len(d.Deltas) != 0 {
		t.Fatal("published old pose", err)
	}
	s.MovementTestClock(2)
	s.MovementTestReadBack()
	if d, err := r.FlushAll(); err != nil || len(d.Deltas) != 1 {
		t.Fatal(d, err)
	}
	x, _ := e.Position()
	if seq, reset, snap := e.Golem_MovementPublication(); seq != 2 || reset == 0 || !snap || x != 10 {
		t.Fatal(seq, reset, snap, x)
	}
	b.SetVelocity(3, 60, 0)
	s.MovementTestClock(3)
	s.MovementTestReadBack()
	if d, err := r.FlushAll(); err != nil || len(d.Deltas) != 1 {
		t.Fatal(d, err)
	}
	if tick, _ := e.Golem_MovementTime(0); tick != 3 {
		t.Fatal("repeat reset", tick)
	}
}

func TestMovementQuietReceipt(t *testing.T) {
	cfg := config(t)
	cfg.CellSize = 0
	s, _ := server.NewServer(cfg)
	e := &server.SyncedPlainMover{}
	e.SetEntityID(3)
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	p := s.MovementTestPeer(1)
	step := func(tick uint64, reset, want bool) {
		t.Helper()
		s.MovementTestClock(tick)
		if reset {
			e.ResetMovementInterpolation()
		}
		if err := s.MovementTestFlush(); err != nil {
			t.Fatal(err)
		}
		if _, _, marker, _ := s.MovementTestDrain(p); marker != want {
			t.Fatal(tick, marker)
		}
	}
	step(1, false, false)
	step(2, true, true)
	step(3, true, false)
	s.MovementTestAck(p.ID, 0)
	step(4, false, true)
	s.MovementTestAck(p.ID, 0)
	step(5, false, false)
}

func TestMovementDelayedACK(t *testing.T) {
	for _, path := range []string{"direct", "wrapped", "broadcast", "callback", "loss"} {
		t.Run(path, func(t *testing.T) {
			cfg := config(t)
			if path == "broadcast" {
				cfg.CellSize = 0
			}
			s, _ := server.NewServer(cfg)
			e := &server.SyncedPaced{}
			e.SetEntityID(3)
			var entity golem.Entity = e
			if path == "wrapped" {
				entity = &wrappedPaced{e}
			}
			if err := s.CreateEntity(entity); err != nil {
				t.Fatal(err)
			}
			peer := s.MovementTestPeer(1)
			if path == "callback" {
				s.OnUpdates(func(_ [][]byte) {
					if s.Tick() == 3 {
						e.SetYaw(42)
					}
				})
			}
			manager := client.NewEntityManager()
			manager.ApplyEntityUpdate(&client.EntityUpdate{Payload: &client.EntityUpdate_PacedState{PacedState: &client.PacedState{EntityId: 3}}})
			type packet struct {
				data                     []byte
				batch, tick, token, mask uint64
			}
			send := func(tick uint64, move, health bool) packet {
				t.Helper()
				s.MovementTestClock(tick)
				if move {
					e.SetPosition(float32(tick), 0)
				}
				if health {
					e.SetHealth(int32(tick))
				}
				if err := s.MovementTestFlush(); err != nil {
					t.Fatal(err)
				}
				var p packet
				peer.MovementBenchInspect(func(tok uint64) { p.token = tok }, nil, func(data []byte, batch, sample uint64) {
					p.data = bytes.Clone(data)
					p.tick, p.batch = sample, batch
					_, n := binary.Uvarint(data)
					_, k := binary.Uvarint(data[n:])
					p.mask, _ = binary.Uvarint(data[n+k:])
				}, nil)
				return p
			}
			send(1, false, false)
			old := send(3, true, true)
			if path == "callback" {
				if old.tick != 3 || old.mask != 15 {
					t.Fatal("OnUpdates split the pose", old)
				}
				return
			}
			if old.tick != 3 || old.mask != 9 {
				t.Fatal("missing initial pose", old)
			}
			newer := send(4, true, true)
			if newer.mask != 8 || newer.tick != 0 {
				t.Fatal("health flushed a pending pose", newer)
			}
			// Receipt precedes application. The manager discards the older revision.
			s.MovementTestDelivered(1, newer.token)
			if path == "loss" {
				s.MovementTestAck(1, old.token)
			} else {
				s.MovementTestDelivered(1, old.token)
			}
			manager.ApplyTimedCompactUpdate(newer.data, newer.batch, newer.tick)
			if path != "loss" {
				manager.ApplyTimedCompactUpdate(old.data, old.batch, old.tick)
			}
			actor := manager.Get(3).(*client.SyncedPaced)
			if actor.PosX() != 0 || actor.Health() != 4 {
				t.Fatal("reordering fixture", actor)
			}
			retry := send(5, false, false)
			if path == "loss" {
				if retry.tick != 4 || retry.mask&7 != 7 {
					t.Fatal("missing immediate recovery", retry)
				}
				s.MovementTestDelivered(1, retry.token)
			} else if retry.mask != 0 {
				t.Fatal("unexpected repeat", retry)
			}
			final := send(6, false, false)
			if final.tick != 4 || final.mask != 1 {
				t.Fatal("lost final pose", final)
			}
			manager.ApplyTimedCompactUpdate(final.data, final.batch, final.tick)
			if actor.PosX() != 4 || actor.Health() != 4 {
				t.Fatal("stale pose after stop", actor)
			}
		})
	}
}

func TestMovementResumeAfterReceipt(t *testing.T) {
	for _, delay := range []uint64{3, 6} {
		for _, path := range []string{"direct", "wrapped", "broadcast", "stopped"} {
			cfg := config(t)
			if path == "broadcast" {
				cfg.CellSize = 0
			}
			s, _ := server.NewServer(cfg)
			e := &server.SyncedPaced{}
			e.SetEntityID(3) // due at 3, 6, 9...
			var entity golem.Entity = e
			if path == "wrapped" {
				entity = &wrappedPaced{e}
			}
			if err := s.CreateEntity(entity); err != nil {
				t.Fatal(err)
			}
			peer := s.MovementTestPeer(1)
			receipt := 4 + delay
			for tick := uint64(1); tick <= receipt+2; tick++ {
				s.MovementTestClock(tick)
				if tick == receipt {
					s.MovementTestAck(peer.ID, 0)
				}
				if tick >= 4 {
					e.SetHealth(int32(tick))
					if path != "stopped" || tick < receipt {
						e.SetPosition(float32(tick), 0)
					}
				}
				if tick == 4 {
					e.ResetMovementInterpolation()
				}
				if err := s.MovementTestFlush(); err != nil {
					t.Fatal(err)
				}
				if tick < receipt || path == "stopped" {
					n, _, marker, _ := s.MovementTestDrain(peer)
					if n != 0 || marker != (tick == 4 || tick == receipt) {
						t.Fatalf("%s delay %d tick %d: packets %d marker %t", path, delay, tick, n, marker)
					}
					continue
				}
				var sample uint64
				n, _, stream, _ := peer.MovementBenchInspect(func(token uint64) { s.MovementTestDelivered(peer.ID, token) }, nil,
					func(_ []byte, _, when uint64) { sample = when }, nil)
				if n != 1 || stream != 0 || tick%3 == 0 && sample != tick || tick%3 != 0 && sample != 0 {
					t.Fatalf("%s delay %d tick %d: packets %d stream %d sample %d", path, delay, tick, n, stream, sample)
				}
			}
		}
	}
}

type customPaced struct {
	*server.SyncedPaced
	polled bool
}

func (e *customPaced) BindDirtyHandle(h *golem.DirtyHandle) bool {
	return !e.polled && e.SyncedPaced.BindDirtyHandle(h)
}

func (e *customPaced) FullUpdate() ([]byte, error) {
	st := e.FullState()
	st.Secret = []byte("custom")
	return (&server.EntityUpdate{Payload: &server.EntityUpdate_PacedState{PacedState: st}}).Marshal(), nil
}

func TestMovementCustomReset(t *testing.T) {
	for _, polled := range []bool{false, true} {
		s, _ := server.NewServer(config(t))
		e := &customPaced{SyncedPaced: &server.SyncedPaced{}, polled: polled}
		e.ApplyState(&server.PacedState{EntityId: 3, Secret: []byte("original")})
		if err := s.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		r := s.MovementTestClock(1)
		if _, err := r.FlushAll(); err != nil {
			t.Fatal(err)
		}
		for _, stream := range []bool{false, true} {
			e.ResetMovementInterpolation()
			want, err := registry.ReplicationFull(e, false)
			if err != nil {
				t.Fatal(err)
			}
			var result registry.FlushResult
			if stream {
				var slab []byte
				var meta []registry.FlushedDeltaMeta
				slab, meta, _, err = r.FlushAllWrappedInto(&result, nil, 0, true, nil, nil, nil)
				if err != nil || len(meta) != 1 || !bytes.Equal(slab[:meta[0].AuthLen], want) {
					t.Fatal("wrong stream baseline", polled, meta, err)
				}
			} else {
				result, err = r.FlushAll()
			}
			if err != nil || len(result.MovementResets) != 1 || len(result.Deltas) != 1 || !bytes.Equal(result.Deltas[0], want) {
				t.Fatal("wrong reset baseline", polled, stream, result, err)
			}
		}
	}
}

func TestLiveRateTransports(t *testing.T) {
	for _, name := range []string{"WebSocket", "WebTransportStream", "WebTransportDatagram", "MixedWrapped"} {
		t.Run(name, func(t *testing.T) {
			cfg := config(t)
			opts := gc.ConnectOptions{Transport: gc.TransportWebTransport, URL: "https://" + cfg.Addr + "/wt", TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
			if name != "WebTransportDatagram" && name != "MixedWrapped" {
				cfg.StateUpdateLane = golem.StateUpdateLaneStream
			}
			if name == "WebSocket" {
				cfg.Transport = golem.TransportWebSocket
				cfg.DevSelfSignedCert = false
				l, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				cfg.Addr = l.Addr().String()
				l.Close()
				opts = gc.ConnectOptions{Transport: gc.TransportWebSocket, URL: "ws://" + cfg.Addr + "/ws"}
			}
			s, _ := server.NewServer(cfg)
			e := &server.SyncedPaced{}
			e.SetEntityID(3)
			var entity golem.Entity = e
			if name == "MixedWrapped" {
				e.ApplyState(&server.PacedState{EntityId: 3, Secret: []byte("original")})
				entity = &customPaced{SyncedPaced: e}
			}
			if err := s.CreateEntity(entity); err != nil {
				t.Fatal(err)
			}
			s.OnConnect(func(sess *golem.Session) {
				if name == "MixedWrapped" && sess.TransportKind() == golem.TransportWebSocket {
					s.SetOwner(3, sess.ID)
				}
				s.AssignFOI(sess.ID, 3, 16, 2)
			})
			var active atomic.Bool
			var writes int
			first := make(chan uint64, 1)
			s.OnTick(func(_ float64, s *golem.Server) {
				if !active.Load() || writes >= 61 {
					return
				}
				if writes == 0 {
					if s.Tick()%3 != 1 {
						return
					}
					first <- s.Tick()
				}
				writes++
				e.SetPosition(float32(writes), 0)
				e.SetYaw(float32(writes * 2))
			})
			ctx := start(t, s)
			connectPeer := func(opts gc.ConnectOptions) <-chan received {
				c := client.CreateClient()
				seen := make(chan received, 128)
				c.Entities.OnMovementFrame(func(ent client.SyncedEntity, u client.MovementFrame) {
					actor := ent.(*client.SyncedPaced)
					if name == "MixedWrapped" {
						want := ""
						if opts.Transport == gc.TransportWebSocket {
							want = "custom"
						}
						if string(actor.Secret()) != want {
							t.Errorf("%v at x=%v: got secret %q, want %q", opts.Transport, actor.PosX(), actor.Secret(), want)
						}
					}
					seen <- received{MovementFrame: u, x: actor.PosX(), yaw: actor.Yaw()}
				})
				if err := c.Connect(ctx, opts); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Disconnect() })
				next(t, ctx, seen, 0)
				return seen
			}
			peers := []<-chan received{connectPeer(opts)}
			if name == "MixedWrapped" {
				ws := httptest.NewServer(s.WebSocketHandler())
				t.Cleanup(ws.Close)
				peers = append(peers, connectPeer(gc.ConnectOptions{Transport: gc.TransportWebSocket, URL: "ws" + ws.URL[4:] + "/ws"}))
			}
			active.Store(true)
			var base uint64
			select {
			case base = <-first:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			check := func(x int, tick uint64) {
				t.Helper()
				for _, seen := range peers {
					select {
					case u := <-seen:
						if u.x != float32(x) || u.yaw != float32(2*x) || u.SampleTick != tick || u.Baseline != (tick == 0) {
							t.Fatalf("want x=%d tick=%d, got %+v", x, tick, u)
						}
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
			}
			for x := 3; x <= 60; x += 3 {
				check(x, base+uint64(x)-1)
			}
			check(61, base+60)
			for i := 62; i <= 64; i++ {
				x := i
				sent := make(chan uint64, 1)
				if err := s.Post(func(s *golem.Server) {
					e.SetPosition(float32(x), 0)
					e.SetYaw(float32(2 * x))
					if x == 63 {
						e.ResetMovementInterpolation()
						sent <- 0
					} else {
						e.ForceMovementSample()
						sent <- s.Tick()
					}
				}); err != nil {
					t.Fatal(err)
				}
				select {
				case tick := <-sent:
					check(x, tick)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			t.Log("20 scheduled samples for 60 writes, final pose with original tick, force, reset and resumed timing passed")
		})
	}
}

func TestMovementClientWorkerTeleport(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneDatagram, golem.StateUpdateLaneStream} {
		cfg := config(t)
		cfg.StateUpdateLane = lane
		root := partition(t, cfg)
		a, b := root.Workers()[0], root.Workers()[1]
		actor := &server.SyncedPaced{}
		actor.ApplyState(&server.PacedState{EntityId: 3, PosX: -2, Secret: []byte("private")})
		if err := a.CreateEntity(actor); err != nil {
			t.Fatal(err)
		}
		a.OnConnect(func(sess *golem.Session) {
			viewer := server.NewSyncedRunner(-1, 0, 0, 0, nil, 100+sess.ID)
			if err := a.SpawnAvatar(sess, viewer, golem.AvatarOptions{FOIRadius: 10}); err != nil {
				t.Error(err)
			}
		})
		ctx := start(t, root)
		c := client.CreateClient()
		seen := make(chan received, 64)
		c.Entities.OnMovementFrame(func(ent client.SyncedEntity, u client.MovementFrame) {
			if e, ok := ent.(*client.SyncedPaced); ok {
				seen <- received{MovementFrame: u, x: e.PosX(), size: len(e.Secret())}
			}
		})
		if err := c.Connect(ctx, gc.ConnectOptions{Transport: gc.TransportWebTransport, URL: "https://" + cfg.Addr + "/wt", TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}); err != nil {
			t.Fatal(err)
		}
		defer c.Disconnect()
		next(t, ctx, seen, -2)
		posted := make(chan (<-chan error), 1)
		if err := a.Post(func(*golem.Server) { posted <- a.Teleport(3, golem.TeleportTarget{Position: p.Vec3{X: 4}}) }); err != nil {
			t.Fatal(err)
		}
		var done <-chan error
		select {
		case done = <-posted:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if snap := next(t, ctx, seen, 4); snap.SampleTick != 0 || snap.size != 0 {
			t.Fatal("invalid landing", snap)
		}
		if err := b.Post(func(*golem.Server) { actor.SetPosition(6, 0); actor.ForceMovementSample() }); err != nil {
			t.Fatal(err)
		}
		select {
		case u := <-seen:
			if u.x != 6 || u.SampleTick == 0 || u.size != 0 {
				t.Fatal("movement after teleport", lane, u)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

// Decode the actual queues with a persistent generated manager. Keep equal
// revisions, redactions and the distinction between wire time and playback.
type poseTrace struct {
	m            *client.EntityManager
	ids          map[int64]uint64
	snaps, poses int
	x            float32
	tick         uint64
	secret       string
}

func (r *poseTrace) read(t *testing.T, peer *golem.Session, batch uint64) {
	t.Helper()
	if r.m == nil {
		r.m = client.NewEntityManager()
		r.m.OnMovementFrame(func(ent client.SyncedEntity, u client.MovementFrame) {
			e, ok := ent.(*client.SyncedPaced)
			if !ok || e.EntityID() != 3 {
				return
			}
			if u.SampleTick == 0 && r.poses != 0 {
				r.snaps++
			}
			r.poses++
			r.tick, r.x, r.secret = u.SampleTick, e.PosX(), string(e.Secret())
		})
	}
	r.ids = map[int64]uint64{}
	peer.MovementBenchInspect(func(uint64) {}, nil, func(data []byte, b, s uint64) {
		r.m.ApplyTimedCompactUpdate(data, b, s)
	}, func(frame []byte) {
		if frame[0] != 10 {
			return
		}
		size, n := binary.Uvarint(frame[1:])
		if n <= 0 || size != uint64(len(frame)-1-n) {
			t.Fatalf("invalid frame %x", frame)
		}
		var msg client.EntityUpdate
		if err := msg.Unmarshal(frame[1+n:]); err != nil {
			t.Fatal(err)
		}
		if st, ok := msg.Payload.(*client.EntityUpdate_PacedState); ok {
			r.ids[st.PacedState.EntityId] = msg.MovementReset
		} else if msg.MovementReset != 0 {
			t.Fatalf("reset in delta: %+v", msg)
		}
		r.m.ApplyTimedUpdate(&msg, batch)
	})
}

func TestMovementTransferredView(t *testing.T) {
	for _, missed := range []bool{false, true} {
		root := partition(t, config(t))
		a, b := root.Workers()[0], root.Workers()[1]
		e := &server.SyncedPaced{}
		e.ApplyState(&server.PacedState{EntityId: 3, PosX: -2, Secret: []byte("private")})
		if err := a.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		peer := a.MovementTestRoute(1)
		if err := a.AssignFOI(1, 3, 10, 1); err != nil {
			t.Fatal(err)
		}
		step := func(tick uint64) {
			t.Helper()
			for _, w := range []*golem.Worker{a, b} {
				if err := w.MovementTestStep(tick, tick); err != nil {
					t.Fatal(err)
				}
			}
		}
		var trace poseTrace
		step(1)
		trace.read(t, peer, 1)
		if missed {
			a.RemoveFOI(1)
		}
		e.ResetMovementInterpolation()
		step(2)
		trace.read(t, peer, 2)
		if !missed {
			a.MovementTestAck(1, 0)
		}
		a.RemoveFOI(1)
		e.SetPosition(-4, 0)
		e.ForceMovementSample()
		step(3)
		for _, pair := range [][2]*golem.Worker{{a, b}, {b, a}, {a, b}} {
			if err := pair[0].MovementTestTransfer(1, pair[1]); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.AssignFOI(1, 3, 10, 1); err != nil {
			t.Fatal(err)
		}
		step(4)
		trace.read(t, peer, 4)
		if trace.snaps != 1 || trace.secret != "" || trace.x != -4 || (trace.tick == 0) != missed || trace.ids[3] == 0 {
			t.Fatal("wrong transferred baseline", missed, trace)
		}
	}
}

func TestMovementCrossingResetHistory(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		for _, path := range []string{"sameTick", "delayed", "owner", "newReset"} {
			t.Run(string(lane)+"/"+path, func(t *testing.T) {
				cfg := config(t)
				cfg.StateUpdateLane = lane
				root := partition(t, cfg)
				a, b := root.Workers()[0], root.Workers()[1]
				arriving, resident := a.MovementTestRoute(1), b.MovementTestRoute(2)
				player := server.NewSyncedRunner(-0.2, 0, 0, 0, nil, 1)
				if err := a.SpawnAvatar(arriving, player, golem.AvatarOptions{FOIRadius: 10}); err != nil {
					t.Fatal(err)
				}
				if err := b.AssignFOI(2, 3, 10, 1); err != nil {
					t.Fatal(err)
				}
				e := &server.SyncedPaced{}
				e.ApplyState(&server.PacedState{EntityId: 3, PosX: -2, Secret: []byte("private")})
				owner := int64(2)
				if path == "owner" {
					owner = 1
					b.OnUpdates(func([][]byte) {}) // exercise the general delivery path
				}
				if err := a.CreateEntity(e, owner); err != nil {
					t.Fatal(err)
				}
				cross := uint64(4)
				if path == "sameTick" {
					cross = 3
				}
				a.OnTick(func(_ float64, w *golem.Worker) {
					switch w.MovementTick() {
					case 3:
						e.SetPosition(-6, 0)
						e.ResetMovementInterpolation()
					case 4:
						e.SetPosition(-5.5, 0)
					case 5:
						e.SetPosition(-8, 0)
						e.ResetMovementInterpolation()
					}
					if w.MovementTick() == cross {
						player.SetPosition(0.2, 0)
					}
				})
				step := func(w *golem.Worker, tick uint64) {
					t.Helper()
					if err := w.MovementTestStep(tick, tick); err != nil {
						t.Fatal(err)
					}
				}
				step(a, 1)
				step(b, 1)
				step(a, 2)
				step(b, 2)
				var moving, staying poseTrace
				moving.read(t, arriving, 2)
				staying.read(t, resident, 2)

				// Both viewers know the entity. Only the crossing player sees
				// the snap before B processes its coalesced replica inbox.
				step(a, 3)
				moving.read(t, arriving, 3)
				if moving.snaps != 1 || moving.ids[3] == 0 {
					t.Fatal("source did not send the reset")
				}
				if cross == 4 {
					a.MovementTestAck(1, 0)
					step(a, 4)
					moving.read(t, arriving, 4)
				}
				arrival := cross
				if path == "newReset" {
					step(a, 5)
					arrival = 5
				}
				step(b, arrival)
				if player.Server() != b.Server {
					t.Fatal("player did not cross")
				}
				x, _ := e.Position()
				moving.read(t, arriving, arrival)
				staying.read(t, resident, arrival)
				want := 1
				if path == "newReset" {
					want = 2
				}
				if moving.snaps != want || staying.snaps != 1 || moving.x != x || staying.x != x ||
					moving.ids[3] == 0 || moving.ids[3] != staying.ids[3] ||
					(moving.secret == "private") != (owner == 1) || (staying.secret == "private") != (owner == 2) {
					t.Fatal("unexpected crossing result", moving, staying)
				}
			})
		}
	}
}

func stepWorker(t *testing.T, w *golem.Worker, tick uint64) {
	t.Helper()
	if err := w.MovementTestStep(tick, tick); err != nil {
		t.Fatal(err)
	}
}

// The session arrives after B has drained its replica inbox. Its stale
// arrival refresh must not cause another reset when the pose catches up.
func TestMovementArrivalBeforeReplica(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		cfg := config(t)
		cfg.StateUpdateLane = lane
		root := partition(t, cfg)
		a, b := root.Workers()[0], root.Workers()[1]
		incoming, resident := a.MovementTestRoute(1), b.MovementTestRoute(2)
		player := server.NewSyncedRunner(-0.2, 0, 0, 0, nil, 1)
		if err := a.SpawnAvatar(incoming, player, golem.AvatarOptions{FOIRadius: 10}); err != nil {
			t.Fatal(err)
		}
		if err := b.AssignFOI(2, 3, 10, 1); err != nil {
			t.Fatal(err)
		}
		e := &server.SyncedPaced{}
		e.ApplyState(&server.PacedState{EntityId: 3, PosX: -2})
		if err := a.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		if err := a.CreateEntity(server.NewSyncedRunner(-30, 0, 0, 0, nil, 6)); err != nil {
			t.Fatal(err)
		}
		a.OnTick(func(_ float64, w *golem.Worker) {
			switch w.MovementTick() {
			case 3:
				e.SetPosition(-6, 0)
				e.ResetMovementInterpolation()
				player.SetPosition(.2, 0)
			case 4:
				e.SetPosition(-5.5, 0)
			case 5:
				e.SetPosition(-8, 0)
				e.ResetMovementInterpolation()
			}
		})
		var moving, staying poseTrace
		stepWorker(t, a, 1)
		stepWorker(t, b, 1)
		a.Teleport(6, golem.TeleportTarget{Position: p.Vec3{X: 33}})
		stepWorker(t, a, 2)
		moving.read(t, incoming, 2)
		staying.read(t, resident, 2)
		b.OnArrival(func(ent golem.Entity, _ golem.WorkerID) {
			if ent.EntityID() == 6 {
				stepWorker(t, a, 3)
				moving.read(t, incoming, 3)
			}
		})
		stepWorker(t, b, 3)
		moving.read(t, incoming, 3)
		staying.read(t, resident, 3)
		if player.Server() != b.Server || moving.snaps != 1 || moving.x != -6 || staying.snaps != 0 {
			t.Fatal("expected session ahead of replica", lane, moving, staying)
		}
		for tick := uint64(4); tick <= 5; tick++ {
			b.MovementTestAck(1, 0)
			b.MovementTestAck(2, 0)
			stepWorker(t, a, tick)
			stepWorker(t, b, tick)
			moving.read(t, incoming, tick)
			staying.read(t, resident, tick)
			x, _ := e.Position()
			if moving.snaps != int(tick-3) || moving.snaps != staying.snaps || moving.x != x || staying.x != x {
				t.Fatal("reset replay or missed teleport", lane, tick, moving, staying)
			}
		}
	}
}

// C still has the old replica when the viewer leaves A. B has already
// exposed the landing to A but has not stepped its dynamic body yet.
func TestMovementThirdWorkerDuringLanding(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		cfg := config(t)
		cfg.StateUpdateLane = lane
		root, err := golem.NewPartitionedServer(cfg, golem.PartitionConfig{
			Connect: func(*golem.Session) golem.WorkerID { return 0 },
			Bounds:  golem.Bounds{Min: golem.Point{X: -50, Y: -50}, Max: golem.Point{X: 50, Y: 50}},
			Sites:   []golem.Point{{X: -25}, {X: 25}, {Y: 25}}, WorkerFOI: 15})
		if err != nil {
			t.Fatal(err)
		}
		a, b, c := root.Workers()[0], root.Workers()[1], root.Workers()[2]
		src, dst := collisioncp.New(), collisioncp.New()
		for _, w := range root.Workers() {
			server.NewWorkerRuntime(w)
		}
		a.SetCollisionBackend(src)
		b.SetCollisionBackend(dst)
		c.SetCollisionBackend(collisioncp.New())
		e := &server.SyncedPaced{}
		e.ApplyState(&server.PacedState{EntityId: 3, PosX: -2})
		if err := a.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		src.AddDynamic(3, collision.Circle{R: 1}, 1, 1, false, 1, 1, -2, 0)
		peer := a.MovementTestRoute(1)
		if err := a.AssignFOI(1, 3, 10, 1); err != nil {
			t.Fatal(err)
		}
		var trace poseTrace
		for _, w := range root.Workers() {
			stepWorker(t, w, 1)
		}
		trace.read(t, peer, 1)
		stepWorker(t, b, 2)
		done := a.Teleport(3, golem.TeleportTarget{Position: p.Vec3{X: 4}})
		stepWorker(t, a, 2)
		stepWorker(t, c, 2)
		trace.read(t, peer, 2)
		if _, ok := c.Replica(3); !ok {
			t.Fatal("missing third replica")
		}
		a.OnTick(func(_ float64, w *golem.Worker) {
			if err := a.MoveSession(1, c.ID(), func(dest *golem.Worker, _ *golem.Session, err error) {
				if err != nil || dest != c {
					t.Fatal("session move", err)
				}
			}); err != nil {
				t.Fatal(err)
			}
		})
		b.OnTick(func(_ float64, w *golem.Worker) {
			stepWorker(t, a, 3)
			trace.read(t, peer, 3)
			if trace.x != 4 || trace.snaps != 1 {
				t.Fatal("missing early landing", trace)
			}
			stepWorker(t, c, 3)
			trace.read(t, peer, 3)
			dst.SetVelocity(3, 60, 0)
		})
		stepWorker(t, b, 3)
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("missing teleport result")
		}
		c.MovementTestAck(1, 0)
		stepWorker(t, c, 4)
		trace.read(t, peer, 4)
		if trace.snaps != 1 || trace.x != 5 || trace.tick != 3 {
			t.Fatal("landing correction", lane, trace)
		}
	}
}

func TestMovementArrivalCallbackAndOwnershipRefresh(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		for _, callback := range []bool{false, true} {
			cfg := config(t)
			cfg.StateUpdateLane = lane
			root := partition(t, cfg)
			a, b := root.Workers()[0], root.Workers()[1]
			incoming, resident := a.MovementTestRoute(1), b.MovementTestRoute(2)
			player := server.NewSyncedRunner(-0.2, 0, 0, 0, nil, 1)
			if err := a.SpawnAvatar(incoming, player, golem.AvatarOptions{FOIRadius: 10}); err != nil {
				t.Fatal(err)
			}
			if err := b.AssignFOI(2, 3, 10, 1); err != nil {
				t.Fatal(err)
			}
			e := &server.SyncedPaced{}
			e.ApplyState(&server.PacedState{EntityId: 3, PosX: 2, Secret: []byte("private")})
			if err := b.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			var moving, staying poseTrace
			for tick := uint64(1); tick <= 2; tick++ {
				stepWorker(t, b, tick)
				stepWorker(t, a, tick)
				moving.read(t, incoming, tick)
				staying.read(t, resident, tick)
			}
			a.OnTick(func(_ float64, w *golem.Worker) {
				if w.MovementTick() == 3 {
					player.SetPosition(.2, 0)
				}
			})
			reset := func() { e.SetPosition(6, 0); e.ResetMovementInterpolation() }
			b.OnTick(func(_ float64, w *golem.Worker) {
				switch w.MovementTick() {
				case 3:
					if callback {
						e.SetHealth(2)
					} else {
						reset()
						if !b.SetOwner(3, 2) {
							t.Fatal("owner change")
						}
					}
				case 4:
					e.SetPosition(6.5, 0)
				case 5:
					e.SetPosition(7, 0)
					e.ForceMovementSample()
				}
			})
			if callback {
				b.OnUpdates(func([][]byte) {
					if b.MovementTick() == 3 {
						reset()
					}
				})
			}
			for tick := uint64(3); tick <= 5; tick++ {
				stepWorker(t, a, tick)
				stepWorker(t, b, tick)
				moving.read(t, incoming, tick)
				staying.read(t, resident, tick)
				if tick == 3 && (player.Server() != b.Server || moving.snaps != 1 || moving.x != 6) {
					t.Fatal("missing initial arrival reset", lane, callback, moving)
				}
				if moving.secret != "" || (staying.secret == "private") != (!callback) {
					t.Fatal("wrong ownership view", lane, callback, moving, staying)
				}
			}
			if moving.snaps != 1 || staying.snaps != 1 || moving.x != 7 || staying.x != 7 || moving.tick != 5 || staying.tick != 5 {
				t.Fatal("expected one snap followed by timed movement", lane, callback, moving, staying)
			}
		}
	}
}

// A and B pause on different passes. Only teleports published during
// each pause need replay, even when the affected entities stop moving.
func TestMovementSelectiveThaw(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		cfg := config(t)
		cfg.StateUpdateLane = lane
		s, _ := server.NewServer(cfg)
		var movers [3]server.SyncedPaced
		for i := range movers {
			movers[i].SetEntityID(int64(i + 3))
			if err := s.CreateEntity(&movers[i]); err != nil {
				t.Fatal(err)
			}
		}
		a, b := s.MovementTestPeer(1), s.MovementTestPeer(2)
		var x, y poseTrace
		for tick := uint64(1); tick <= 6; tick++ {
			s.MovementTestClock(tick)
			switch tick {
			case 2:
				movers[2].ResetMovementInterpolation()
			case 3:
				s.AssignFOI(1, 999, 16, 2)
				movers[0].ResetMovementInterpolation()
			case 4:
				s.AssignFOI(2, 999, 16, 2)
				movers[1].ResetMovementInterpolation()
			case 6:
				s.AssignFOI(1, 3, 16, 2)
				s.AssignFOI(2, 3, 16, 2)
			}
			if err := s.MovementTestFlush(); err != nil {
				t.Fatal(err)
			}
			x.read(t, a, tick)
			y.read(t, b, tick)
			s.MovementTestAck(1, 0)
			s.MovementTestAck(2, 0)
		}
		if len(x.ids) != 2 || x.ids[3] == 0 || x.ids[4] == 0 || len(y.ids) != 1 || y.ids[4] != x.ids[4] ||
			x.snaps != 1 || y.snaps != 1 {
			t.Fatal("wrong thaw recipients", lane, x, y)
		}
	}
}

func TestMovementReplicaLifetimeDuringReuse(t *testing.T) {
	root := partition(t, config(t))
	a, b := root.Workers()[0], root.Workers()[1]
	create := func() *server.SyncedPaced {
		e := &server.SyncedPaced{}
		e.ApplyState(&server.PacedState{EntityId: 3, PosX: -2})
		if err := a.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := create()
	var trace poseTrace
	peer := b.MovementTestRoute(1)
	if err := b.AssignFOI(1, 3, 10, 1); err != nil {
		t.Fatal(err)
	}
	b.OnTick(func(_ float64, w *golem.Worker) {
		if w.MovementTick() == 3 {
			// A reclaims the ID after B ingests the old reset but before
			// B records the frame it is about to send.
			a.DeleteEntity(3)
			e = create()
			for range 10 {
				e.BumpStateRevision()
			}
		}
	})
	for tick := uint64(1); tick <= 5; tick++ {
		switch tick {
		case 2, 3, 4:
			e.ResetMovementInterpolation()
		case 5:
			e.SetPosition(-4, 0)
			e.ForceMovementSample()
			if err := b.AssignFOI(1, 3, 10, 1); err != nil {
				t.Fatal(err)
			}
		}
		for _, w := range []*golem.Worker{a, b} {
			if err := w.MovementTestStep(tick, tick); err != nil {
				t.Fatal(err)
			}
		}
		trace.read(t, peer, tick)
		b.MovementTestAck(1, 0)
		if tick == 3 {
			if trace.snaps != 2 {
				t.Fatal("old resets", trace)
			}
			b.RemoveFOI(1)
		}
		if tick == 5 && (trace.snaps != 3 || trace.x != -4) {
			t.Fatal("old replica masked replacement's first reset", trace)
		}
	}
}

func TestMovementResetBeforeOrdinaryCrossing(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		cfg := config(t)
		cfg.StateUpdateLane = lane
		testMovementCrossing(t, cfg, false)
		testMovementCrossing(t, cfg, true)
	}
}

func testMovementCrossing(t *testing.T, cfg golem.ServerConfig, callback bool) {
	root := partition(t, cfg)
	a, b := root.Workers()[0], root.Workers()[1]
	if callback {
		b.OnUpdates(func([][]byte) {})
	}
	peer := b.MovementTestRoute(1)
	if err := b.AssignFOI(1, 3, 10, 1); err != nil {
		t.Fatal(err)
	}
	original := a.MovementTestRoute(2)
	if err := a.AssignFOI(2, 3, 10, 1); err != nil {
		t.Fatal(err)
	}
	e := &server.SyncedPaced{}
	e.ApplyState(&server.PacedState{EntityId: 3, PosX: -2})
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	a.OnTick(func(_ float64, w *golem.Worker) {
		if w.MovementTick() == 2 {
			e.SetPosition(2, 0)
			e.ResetMovementInterpolation()
		}
	})
	for tick := uint64(1); tick <= 2; tick++ {
		for _, w := range []*golem.Worker{a, b} {
			if err := w.MovementTestStep(tick, tick); err != nil {
				t.Fatal(err)
			}
		}
		if tick == 1 {
			a.MovementTestDrain(original)
			if _, n, _, _ := b.MovementTestDrain(peer); n == 0 {
				t.Fatal("viewer must know replica before crossing")
			}
		}
	}
	requireMovementSnap(t, peer, e)
	if _, r, snap := e.Golem_MovementPublication(); e.Server() != b.Server || r == 0 || snap {
		t.Fatal("stale snap on ordinary arrival", r, snap)
	}
	if tick, _ := e.Golem_MovementTime(0); tick != 2 {
		t.Fatal("lost crossing time", tick)
	}
	if _, n, marker, _ := a.MovementTestDrain(original); n == 0 {
		t.Fatal("original viewer missed reset")
	} else if marker {
		a.MovementTestAck(2, 0)
	}
	if err := a.MovementTestStep(3, 3); err != nil {
		t.Fatal(err)
	}
	raw, err := registry.ReplicationFull(e, true)
	if err != nil {
		t.Fatal(err)
	}
	timed := false
	original.MovementBenchInspect(func(uint64) {}, nil, nil, func(frame []byte) {
		timed = timed || bytes.Equal(frame, golem.WrapEntityUpdate(raw))
	})
	if !timed {
		t.Fatal("original viewer snapped twice")
	}
}

func requireMovementSnap(t *testing.T, peer *golem.Session, e *server.SyncedPaced) {
	t.Helper()
	meta := e.Golem_MovementBaseline()
	if meta.Reset == 0 || meta.Tick == 0 {
		t.Fatal("missing teleport ID or time", meta)
	}
	requireMovementFull(t, peer, e, meta.Tick)
}

func requireMovementFull(t *testing.T, peer *golem.Session, e *server.SyncedPaced, tick uint64) {
	t.Helper()
	raw, err := e.PublicFullUpdate()
	if err != nil {
		t.Fatal(err)
	}
	meta := e.Golem_MovementBaseline()
	if meta.Tick != tick {
		t.Fatal("wrong full state tick", meta.Tick, tick)
	}
	want := golem.WrapEntityUpdate(meta.AppendTo(raw))
	full := 0
	n, _, _, _ := peer.MovementBenchInspect(func(uint64) {}, nil, nil, func(frame []byte) {
		if bytes.Equal(frame, want) {
			full++
		}
		if frame[0] == want[0] && !bytes.Equal(frame, want) || bytes.Contains(frame, []byte("private")) {
			t.Fatalf("unexpected frame %x, want %x", frame, want)
		}
	})
	if n != 0 || full != 1 {
		t.Fatal("wanted one ordered public state", tick, n, full)
	}
}

func TestMovementPhysicalSettlement(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		for _, order := range []string{"coalesced", "early", "quiet", "changed", "changedQuiet", "nextPose", "nextPrivate", "secondTeleport", "moveViewer"} {
			cfg := config(t)
			cfg.StateUpdateLane = lane
			root := partition(t, cfg)
			a, b := root.Workers()[0], root.Workers()[1]
			src, dst := collisioncp.New(), collisioncp.New()
			a.SetCollisionBackend(src)
			b.SetCollisionBackend(dst)
			e := &server.SyncedPaced{}
			e.ApplyState(&server.PacedState{EntityId: 3, PosX: -2, Secret: []byte("private")})
			if err := a.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			src.AddDynamic(3, collision.Circle{R: 1}, 1, 1, false, 1, 1, -2, 0)
			peer := a.MovementTestRoute(1)
			if err := a.AssignFOI(1, 3, 10, 1); err != nil {
				t.Fatal(err)
			}
			step := func(w *golem.Worker, tick uint64) {
				t.Helper()
				if err := w.MovementTestStep(tick, tick); err != nil {
					t.Fatal(err)
				}
			}
			step(a, 1)
			step(b, 1)
			a.MovementTestDrain(peer)
			done := a.Teleport(3, golem.TeleportTarget{Position: p.Vec3{X: 4}})
			step(a, 2)
			a.MovementTestDrain(peer)
			landed := func() {
				step(a, 3)
				if v, ok := a.Replica(3); !ok || v.Position.X != 4 {
					t.Fatal("missing physics projection", v)
				}
				requireMovementSnap(t, peer, e)
				if lane == golem.StateUpdateLaneDatagram {
					a.MovementTestAck(1, 0)
				}
			}
			overtaken := order == "changedQuiet" || order == "nextPose" || order == "nextPrivate"
			if order != "coalesced" {
				// Let the source settle after installation but before the destination flush.
				b.OnTick(func(_ float64, w *golem.Worker) {
					switch w.MovementTick() {
					case 3:
						landed()
						if order == "moveViewer" {
							if err := a.MovementTestTransfer(1, b); err != nil {
								t.Fatal(err)
							}
						} else if order == "changed" || overtaken {
							e.SetHealth(7)
						} else if order == "secondTeleport" {
							if err := dst.TryTeleportBody(3, 8, 0); err != nil {
								t.Fatal(err)
							}
						}
					case 4:
						if order == "nextPose" {
							e.SetYaw(21)
							e.ForceMovementSample()
						} else if order == "nextPrivate" {
							e.SetSecret([]byte("private2"))
						}
					}
				})
			}
			step(b, 3)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatal("transfer did not land")
			}
			if order == "coalesced" {
				landed()
			}
			if order == "moveViewer" {
				requireMovementFull(t, peer, e, 3)
				continue
			}
			next := uint64(4)
			if overtaken || order == "quiet" {
				// Replace the unread flush in the source inbox. A quiet physics
				// step must preserve both duplicate suppression and real corrections.
				step(b, next)
				next++
			}
			step(a, 4)
			if order == "secondTeleport" {
				if x, _ := e.Position(); x != 8 {
					t.Fatal("second teleport did not reach the entity", x)
				}
				requireMovementSnap(t, peer, e)
				a.MovementTestAck(1, 0)
			} else if order == "changed" || overtaken {
				source := uint64(3)
				if order == "nextPose" {
					source = 4
				}
				requireMovementFull(t, peer, e, source)
				a.MovementTestAck(1, 0)
			} else if n, stream, _, _ := a.MovementTestDrain(peer); n != 0 || stream != 0 {
				t.Fatal("duplicate landing", lane, order, n, stream)
			}
			e.SetYaw(42)
			e.ForceMovementSample()
			step(b, next)
			step(a, 5)
			_, incremental, _ := a.MovementTestReplica(3)
			if !incremental {
				t.Fatal("first ordinary move repeated the snap", lane, order)
			}
			a.MovementTestDrain(peer)
		}
	}
}

func TestMovementProjectedCallback(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		for _, change := range []string{"pose", "private", "unchanged", "reset", "resetOvertaken"} {
			t.Run(string(lane)+"/"+change, func(t *testing.T) {
				cfg := config(t)
				cfg.StateUpdateLane = lane
				root := partition(t, cfg)
				a, b := root.Workers()[0], root.Workers()[1]
				peer := b.MovementTestRoute(1)
				if err := b.AssignFOI(1, 3, 10, 1); err != nil {
					t.Fatal(err)
				}
				e := &server.SyncedPaced{}
				e.ApplyState(&server.PacedState{EntityId: 3, PosX: -2})
				if err := a.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
				a.OnUpdates(func([][]byte) {
					if a.MovementTick() == 2 {
						e.SetPosition(-4, 0)
						e.ResetMovementInterpolation()
					}
				})
				a.OnTick(func(_ float64, w *golem.Worker) {
					switch w.MovementTick() {
					case 2:
						e.SetHealth(2)
					case 3:
						if change == "reset" || change == "resetOvertaken" {
							e.SetPosition(-8, 0)
							e.ResetMovementInterpolation()
						} else if change != "unchanged" {
							e.SetHealth(7)
						}
					case 4:
						if change == "pose" || change == "resetOvertaken" {
							e.SetYaw(42)
							e.ForceMovementSample()
						} else {
							e.SetSecret([]byte("private"))
						}
					}
				})
				step := func(w *golem.Worker, tick uint64) {
					t.Helper()
					if err := w.MovementTestStep(tick, tick); err != nil {
						t.Fatal(err)
					}
				}
				step(a, 1)
				step(b, 1)
				b.MovementTestDrain(peer)
				step(a, 2)
				step(b, 2)
				requireMovementSnap(t, peer, e)
				first := e.Golem_MovementBaseline().Reset
				b.MovementTestAck(1, 0)
				step(a, 3)
				if change == "reset" {
					step(b, 3)
				} else {
					step(a, 4)
					step(b, 4)
				}
				switch change {
				case "reset", "resetOvertaken":
					requireMovementSnap(t, peer, e)
					if second := e.Golem_MovementBaseline().Reset; first == 0 || second <= first {
						t.Fatal("viewer cannot distinguish consecutive resets", first, second)
					}
				case "pose":
					requireMovementFull(t, peer, e, 4)
				case "private":
					requireMovementFull(t, peer, e, 2)
				case "unchanged":
					if n, stream, _, _ := b.MovementTestDrain(peer); n != 0 || stream != 0 {
						t.Fatal("private-only change reached a public viewer", n, stream)
					}
				}
			})
		}
	}
}

func TestMovementResetIdentity(t *testing.T) {
	e := &server.SyncedPaced{}
	e.SetEntityID(3)
	e.ResetMovementInterpolation()
	initial := e.Golem_MovementBaseline()
	first, rev := initial.Reset, initial.Revision
	e.ForceMovementSample()
	if next := e.Golem_MovementBaseline().Reset; next != first {
		t.Fatal("ordinary force changed the reset ID")
	}
	e.ResetMovementInterpolation()
	updated := e.Golem_MovementBaseline()
	second, next := updated.Reset, updated.Revision
	if first == 0 || second <= first || next <= rev {
		t.Fatal("same-position reset reused an ID or revision", first, second, rev, next)
	}
	e.ApplyState(&server.PacedState{EntityId: 3})
	if reset := e.Golem_MovementBaseline().Reset; reset != 0 {
		t.Fatal("restored a transient reset")
	}
	e.ResetMovementInterpolation()
	e.FlushDelta()
	if seq, reset, snap := e.Golem_MovementPublication(); seq != 2 || reset <= second || !snap {
		t.Fatal("unexpected restored publication", seq, reset, snap)
	}
}

func TestMovementCallbackTeleport(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		s, _ := server.NewServer(config(t))
		e := &server.SyncedPaced{}
		e.SetEntityID(3)
		var entity golem.Entity = e
		if wrapped {
			entity = &wrappedPaced{e}
		}
		if err := s.CreateEntity(entity); err != nil {
			t.Fatal(err)
		}
		peer := s.MovementTestPeer(1)
		s.OnUpdates(func([][]byte) {
			if s.Tick() == 3 {
				e.SetPosition(10, 0)
				e.ResetMovementInterpolation()
			}
		})
		for tick := uint64(1); tick <= 5; tick++ {
			s.MovementTestClock(tick)
			if tick == 3 {
				e.SetPosition(1, 0)
				e.SetHealth(5)
			}
			if err := s.MovementTestFlush(); err != nil {
				t.Fatal(err)
			}
			switch tick {
			case 3:
				for _, compact := range []bool{true, false} {
					data, mask, _, err := s.MovementTestEncoding(entity, 1, compact)
					if err != nil || len(data) != 0 || mask != 0 {
						t.Fatal("movement-only retry exposed a pending reset", data, mask, err)
					}
				}
				want, err := e.MarshalCompactDeltaMask(8)
				if err != nil {
					t.Fatal(err)
				}
				n, _, stream, _ := peer.MovementBenchInspect(func(token uint64) { s.MovementTestDelivered(1, token) }, nil, func(data []byte, _, sample uint64) {
					if sample != 0 || !bytes.Equal(data, want) {
						t.Fatalf("unpublished teleport leaked into health update %x (tick %d)", data, sample)
					}
				}, nil)
				if n != 1 || stream != 0 {
					t.Fatal("missing health record", n, stream)
				}
			case 4:
				requireMovementSnap(t, peer, e)
				s.MovementTestAck(1, 0)
			case 5:
				if n, stream, _, _ := s.MovementTestDrain(peer); n != 0 || stream != 0 {
					t.Fatal("repeated callback snap")
				}
			default:
				s.MovementTestDrain(peer)
			}
		}
	}
}

func TestMovementRespawnSameObject(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		for _, partitioned := range []bool{false, true} {
			cfg := config(t)
			cfg.StateUpdateLane = lane
			var s *golem.Server
			var peer *golem.Session
			var step func(uint64)
			if partitioned {
				w := partition(t, cfg).Workers()[0]
				s = w.Server
				peer = w.MovementTestRoute(1)
				if err := w.AssignFOI(1, 3, 10, 1); err != nil {
					t.Fatal(err)
				}
				step = func(tick uint64) { stepWorker(t, w, tick) }
			} else {
				s, _ = server.NewServer(cfg)
				peer = s.MovementTestPeer(1)
				step = func(tick uint64) {
					s.MovementTestClock(tick)
					if err := s.MovementTestFlush(); err != nil {
						t.Fatal(err)
					}
				}
			}
			e := &server.SyncedPaced{}
			e.ApplyState(&server.PacedState{EntityId: 3, PosX: -2})
			if err := s.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			var trace poseTrace
			deliver := func(tick uint64) {
				step(tick)
				trace.read(t, peer, tick)
				s.MovementTestAck(peer.ID, 0)
			}
			deliver(1)
			e.ResetMovementInterpolation()
			deliver(2)
			first := trace.ids[3]
			if first == 0 || trace.snaps != 1 {
				t.Fatal("missing initial reset", trace)
			}
			s.DeleteEntity(3)
			e.SetPosition(-30, 0)
			if err := s.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			deliver(3)
			if trace.ids[3] == 0 || trace.ids[3] == first || trace.snaps != 2 || trace.x != -30 {
				t.Error("respawn did not snap", lane, partitioned, trace)
			}
			deliver(4)
			e.SetPosition(-31, 0)
			e.ForceMovementSample()
			deliver(5)
			if trace.poses != 4 || trace.snaps != 2 || trace.tick == 0 || trace.x != -31 {
				t.Error("respawn interrupted subsequent movement", lane, partitioned, trace)
			}
		}
	}
}

func TestMovementResetBatchAndReuse(t *testing.T) {
	s, _ := server.NewServer(config(t))
	peer := s.MovementTestPeer(1)
	var movers [8]server.SyncedPaced
	var trace poseTrace
	for i := range movers {
		movers[i].SetEntityID(int64(i + 3))
		if err := s.CreateEntity(&movers[i]); err != nil {
			t.Fatal(err)
		}
	}
	step := func(tick uint64) {
		s.MovementTestClock(tick)
		if err := s.MovementTestFlush(); err != nil {
			t.Fatal(err)
		}
		trace.read(t, peer, tick)
		s.MovementTestAck(peer.ID, 0)
	}
	step(1)
	for i := range movers {
		movers[i].ResetMovementInterpolation()
	}
	step(2)
	if len(trace.ids) != len(movers) {
		t.Fatal("missing reset IDs", trace.ids)
	}
	s.DeleteEntity(4)
	replacement := &server.SyncedPaced{}
	replacement.SetEntityID(4)
	if err := s.CreateEntity(replacement); err != nil {
		t.Fatal(err)
	}
	step(3)
	if id, ok := trace.ids[4]; !ok || id != 0 {
		t.Fatal("ID reuse inherited reset")
	}
}

// A setter finishes after the wrapper captured its bytes and before the
// registry can stamp the record. A lock across the callback would deadlock.
type changingPaced struct {
	*server.SyncedPaced
	afterFull, afterCompact func()
}

type unstablePaced struct {
	*server.SyncedPaced
	t      *testing.T
	writes int
}

func (e *unstablePaced) mutate() {
	e.writes++
	if e.writes > 100 {
		e.t.Fatal("unbounded serialization retries")
	}
	e.BumpStateRevision()
}

func (e *unstablePaced) FullUpdate() ([]byte, error) {
	e.mutate()
	return e.SyncedPaced.FullUpdate()
}

func (e *unstablePaced) MarshalCompactDeltaMask(mask uint64) ([]byte, error) {
	e.mutate()
	return e.SyncedPaced.MarshalCompactDeltaMask(mask)
}

func (e *unstablePaced) MarshalDeltaMask(mask uint64) ([]byte, error) {
	e.mutate()
	return e.SyncedPaced.MarshalDeltaMask(mask)
}

func TestMovementUnstableEncoder(t *testing.T) {
	for _, path := range []string{"full", "compact", "stream", "replica"} {
		t.Run(path, func(t *testing.T) {
			e := &unstablePaced{SyncedPaced: &server.SyncedPaced{}, t: t}
			e.SetEntityID(3)
			var err error
			if path == "replica" {
				// With timing disabled for this capture the outer projection
				// fence alone must catch the changing full-state override.
				w := partition(t, config(t)).Workers()[0]
				if err := w.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
				err = w.MovementTestCapture(e)
			} else {
				s, _ := server.NewServer(config(t))
				if err := s.CreateEntity(e); err != nil {
					t.Fatal(err)
				}
				s.MovementTestClock(1)
				e.SetPosition(-1, 0)
				if path == "full" {
					_, err = registry.ReplicationFull(e, false)
				} else {
					_, _, _, err = s.MovementTestEncoding(e, 1, path == "compact")
				}
			}
			if err == nil || e.writes != registry.MovementEncodeAttempts {
				t.Fatal("wanted bounded retries and error", e.writes, err)
			}
		})
	}
}

func (e *changingPaced) FullUpdate() ([]byte, error) {
	data, err := e.SyncedPaced.FullUpdate()
	if fn := e.afterFull; fn != nil {
		e.afterFull = nil
		fn()
	}
	return data, err
}

func (e *changingPaced) MarshalCompactDeltaMask(mask uint64) ([]byte, error) {
	data, err := e.SyncedPaced.MarshalCompactDeltaMask(mask)
	if fn := e.afterCompact; fn != nil {
		e.afterCompact = nil
		fn()
	}
	return data, err
}

func TestMovementWriteAfterCapture(t *testing.T) {
	s, _ := server.NewServer(config(t))
	e := &changingPaced{SyncedPaced: &server.SyncedPaced{}}
	e.SetEntityID(3)
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	r := s.MovementTestClock(1)
	e.ResetMovementInterpolation()
	e.afterFull = func() {
		e.SetPosition(2, 0)
		e.ForceMovementSample()
	}
	if _, err := r.FlushAll(); err != nil {
		t.Fatal(err)
	}
	s.MovementTestClock(2)
	if out, err := r.FlushAll(); err != nil || len(out.Deltas) != 1 {
		t.Fatal("lost concurrent force", err)
	}
	if tick, _ := e.Golem_MovementTime(0); tick != 1 {
		t.Fatal("stale spawn reset", tick)
	}
	s.MovementTestClock(3)
	e.SetPosition(3, 0)
	if _, err := r.FlushAll(); err != nil {
		t.Fatal(err)
	}
	e.afterCompact = func() {
		done := make(chan struct{})
		go func() { e.SetYaw(42); close(done) }()
		<-done
	}
	data, mask, tick, err := s.MovementTestEncoding(e, 1, true)
	want, _ := e.SyncedPaced.MarshalCompactDeltaMask(7)
	if err != nil || mask != 7 || tick != 3 || !bytes.Equal(data, want) {
		t.Fatal("stale revision or untimed pose", mask, tick, data, err)
	}
}

func TestIndependentSourceTimes(t *testing.T) {
	s, _ := server.NewServer(config(t))
	e := &server.SyncedPaced{}
	e.SetEntityID(3)
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	s.MovementTestClock(1)
	e.SetPosition(1, 2)
	s.MovementTestClock(2)
	e.SetYaw(42)
	s.MovementTestClock(3)
	e.ForceMovementSample()
	e.FlushDelta()
	e.ForceRotationSample()
	e.FlushDelta()
	if times := e.Golem_MovementBaseline(); times.Position != 1 || times.Rotation != 2 || e.LastFlushMask() != 4 {
		t.Fatal(times, e.LastFlushMask())
	}
	s.MovementTestClock(4)
	e.StopTranslation()
	e.FlushDelta()
	_, barrier, reliable := e.Golem_MovementPublication()
	if reset := e.Golem_MovementBaseline().Reset; !reliable || barrier == 0 || reset != 0 {
		t.Fatal("stop confused with teleport")
	}
	s.MovementTestClock(5)
	e.SetYaw(90)
	s.MovementTestClock(6)
	e.SetPosition(2, 2)
	if times := e.Golem_MovementBaseline(); times.Position != 6 || times.Rotation != 5 || times.Stop != 4 || times.X != 1 || times.Y != 2 {
		t.Fatal(times)
	}
	// The latest baseline may cover both the reliable hold and a restart.
	raw, err := registry.ReplicationFull(e, false)
	var baseline server.EntityUpdate
	if err != nil || baseline.Unmarshal(raw) != nil || baseline.StopTick != 4 || baseline.StopX != 1 || baseline.StopY != 2 || baseline.MovementTick != 6 || baseline.MovementLag != 3 || baseline.MovementReset != 0 {
		t.Fatal(err, baseline)
	}
	var roundTrip server.EntityUpdate
	if roundTrip.Unmarshal(baseline.Marshal()) != nil || roundTrip.StopTick != 4 || roundTrip.StopX != 1 || roundTrip.MovementLag != 3 {
		t.Fatal(roundTrip)
	}
	if raw, err = e.FullUpdate(); err != nil || baseline.Unmarshal(raw) != nil || baseline.MovementTick != 0 || baseline.StopTick != 0 || baseline.MovementLag != 0 {
		t.Fatal("persistent state contains movement metadata")
	}
	e.ForceMovementSample()
	raw, err = e.FlushUpdate()
	if err != nil || baseline.Unmarshal(raw) != nil || baseline.MovementTick != 6 || baseline.MovementLag != 3 || baseline.StopTick != 0 {
		t.Fatal(err, baseline)
	}
	e.ResetMovementInterpolation()
	if times := e.Golem_MovementBaseline(); times.Stop != 0 || times.Rotation != 6 {
		t.Fatal(times)
	}
}

func TestMixedPlayback(t *testing.T) {
	for _, delay := range []int{0, 3} {
		for _, stream := range []bool{false, true} {
			cfg := config(t)
			if stream {
				cfg.StateUpdateLane = golem.StateUpdateLaneStream
			}
			srv, _ := server.NewServer(cfg)
			peer := srv.MovementTestPeer(1)
			e := &server.SyncedPaced{}
			e.SetEntityID(3)
			if err := srv.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			e.SetMovementReplicationRate(60)
			manager := client.NewEntityManager()
			var clock gc.PlaybackClock
			var history gc.MovementInterpolator
			var now, prev, peak float64
			var tokens [3]uint64
			var frames int
			manager.OnMovementFrame(func(entity client.SyncedEntity, f client.MovementFrame) {
				if f.HasPosition && f.SampleTick != 0 && f.PositionTick%3 != 1 {
					t.Fatalf("false position endpoint %+v", f)
				}
				clock.ApplyFrame(&history, f, 60, now)
			})
			for i := 1; i <= 120; i++ {
				tick := uint64(i)
				now = float64(tick) * 1000 / 60
				srv.MovementTestClock(tick)
				if tok := tokens[i%3]; tok != 0 {
					srv.MovementTestDelivered(peer.ID, tok)
					tokens[i%3] = 0
				}
				if i%3 == 1 {
					e.SetPosition(float32((i+2)/3)*0.235, 0)
				}
				e.SetYaw(float32((i-1)/3)*40.5 + []float32{16.2, 32.4, 40.5}[(i-1)%3])
				if err := srv.MovementTestFlush(); err != nil {
					t.Fatal(err)
				}
				peer.MovementBenchInspect(func(token uint64) {
					if delay == 0 {
						srv.MovementTestDelivered(peer.ID, token)
					} else {
						tokens[i%3] = token
					}
				}, nil, manager.ApplyTimedCompactUpdate, func(frame []byte) {
					if frame[0] != 10 {
						return
					}
					_, n := binary.Uvarint(frame[1:])
					var update client.EntityUpdate
					if err := update.Unmarshal(frame[1+n:]); err != nil {
						t.Fatal(err)
					}
					manager.ApplyTimedUpdate(&update, tick)
				})
				for j := 0; j < 2; j++ {
					pose, ok := history.Sample(clock.Advance(now + float64(j)*1000/120))
					if !ok {
						t.Fatal("empty history")
					}
					if i > 60 {
						speed := (pose.X - prev) * 120
						if math.Abs(speed-4.7) > 0.0001 {
							t.Fatalf("stream %t delay %d tick %d speed %.8f", stream, delay, i, speed)
						}
						peak = max(peak, speed)
						frames++
					}
					prev = pose.X
				}
			}
			if frames != 120 || math.Abs(peak-4.7) > 0.0001 {
				t.Fatal(frames, peak)
			}
		}
	}
}

func TestForcedFacingPreservesPendingPosition(t *testing.T) {
	srv, _ := server.NewServer(config(t))
	e := new(server.SyncedPaced)
	e.SetEntityID(3)
	if err := srv.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	srv.MovementTestClock(1)
	e.SetPosition(2, 0)
	e.SetYaw(42)
	e.ForceRotationSample()
	raw, err := e.FlushUpdate()
	var u server.EntityUpdate
	if err != nil || u.Unmarshal(raw) != nil || u.MovementMask != 4 || u.MovementTick != 1 {
		t.Fatal("expected rotation only", err, u)
	}
	if pending, _ := e.Golem_DeferredMovement(); pending != 1 {
		t.Fatal("position lost", pending)
	}
	if _, mask, tick, err := srv.MovementTestEncoding(e, 4, true); err != nil || mask != 4 || tick != 1 {
		t.Fatal(err, mask, tick)
	}
	srv.MovementTestClock(3)
	raw, err = e.FlushUpdate()
	if err != nil || u.Unmarshal(raw) != nil || u.MovementMask != 1 || u.MovementTick != 1 {
		t.Fatal("position retimed", err, u)
	}
}

func TestWorkerCoalescedStopAndRestart(t *testing.T) {
	root := partition(t, config(t))
	a, b := root.Workers()[0], root.Workers()[1]
	e := new(server.SyncedPaced)
	e.ApplyState(&server.PacedState{EntityId: 3, PosX: -1})
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	a.OnTick(func(_ float64, w *golem.Worker) {
		switch w.MovementTick() {
		case 1:
			e.SetPosition(-2, 0)
		case 2:
			e.StopTranslation()
		case 3:
			e.SetPosition(-3, 0)
			e.SetYaw(42)
		}
	})
	manager := client.NewEntityManager()
	var history gc.MovementInterpolator
	var clock gc.PlaybackClock
	var now float64
	manager.OnMovementFrame(func(_ client.SyncedEntity, f client.MovementFrame) {
		if !clock.ApplyFrame(&history, f, 60, now) {
			t.Fatal("rejected replica", f)
		}
	})
	// Playback has passed the stop by the time the combined full state arrives.
	const render = 2.5 * 1000 / 60
	for tick := uint64(1); tick <= 3; tick++ {
		if err := a.MovementTestStep(tick, tick); err != nil {
			t.Fatal(err)
		}
		if tick == 2 {
			continue
		}
		if err := b.MovementTestStep(tick, tick); err != nil {
			t.Fatal(err)
		}
		_, incremental, raw := b.MovementTestReplica(3)
		var u client.EntityUpdate
		if err := u.Unmarshal(raw); err != nil || incremental || u.MovementReset != 0 {
			t.Fatalf("expected full replica, incremental %v, %v %+v", incremental, err, u)
		}
		now = float64(tick) * 1000 / 60
		if tick == 3 {
			if u.StopTick != 2 || u.StopX != -2 || u.MovementTick != 3 {
				t.Fatal("missed ordered hold", u)
			}
			now = render + clock.DelayMs()
		}
		manager.ApplyTimedUpdate(&u, tick)
		if p, ok := history.Sample(render); !ok || p.X != -2 {
			t.Fatal("jump on coalesced restart", tick, p)
		}
	}
	if p, ok := history.Sample(render + 8); !ok || p.X >= -2 || p.X <= -3 {
		t.Fatal("restart did not blend", p)
	}
}

func TestStopReadbackPlayback(t *testing.T) {
	for _, lane := range []golem.StateUpdateLane{golem.StateUpdateLaneStream, golem.StateUpdateLaneDatagram} {
		cfg := config(t)
		cfg.StateUpdateLane = lane
		srv, _ := server.NewServer(cfg)
		peer := srv.MovementTestPeer(1)
		e := new(server.SyncedPaced)
		e.SetEntityID(3)
		if err := srv.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		e.SetMovementReplicationRate(60)
		manager := client.NewEntityManager()
		var history gc.MovementInterpolator
		var clock gc.PlaybackClock
		var last gc.MovementFrame
		manager.OnMovementFrame(func(_ client.SyncedEntity, f client.MovementFrame) {
			last = f
			if !clock.ApplyFrame(&history, f, 60, float64(f.BatchTick)*1000/60) {
				t.Fatal("rejected", f)
			}
		})
		flush := func(tick uint64) {
			t.Helper()
			if err := srv.MovementTestFlush(); err != nil {
				t.Fatal(err)
			}
			peer.MovementBenchInspect(func(token uint64) {
				srv.MovementTestDelivered(peer.ID, token)
			}, nil, manager.ApplyTimedCompactUpdate, func(frame []byte) {
				if frame[0] != 10 {
					return
				}
				_, n := binary.Uvarint(frame[1:])
				var u client.EntityUpdate
				if err := u.Unmarshal(frame[1+n:]); err != nil {
					t.Fatal(err)
				}
				manager.ApplyTimedUpdate(&u, tick)
			})
		}
		srv.MovementTestClock(1)
		e.SetPosition(1, 1)
		e.SetYaw(10)
		flush(1)
		srv.MovementTestClock(4)
		e.SetPosition(2, 0.999)
		flush(4)
		srv.MovementTestClock(7)
		e.StopTranslation()
		// Collision readback uses the ordinary position writer after OnTick.
		var writer registry.PositionWriter = e
		const held = float64(float32(2.002))
		writer.SetPosition(float32(held), 1)
		flush(7)
		if !last.Baseline || last.StopTick != 7 || last.PositionTick != 7 || last.StopX != held || last.StopY != 1 {
			t.Fatalf("lane %v lost corrected stop: %+v", lane, last)
		}
		if p, ok := history.Sample(140); !ok || p.X != held || p.Y != 1 {
			t.Fatal("extrapolated through stop", p)
		}
		seq, barrier, _ := e.Golem_MovementPublication()
		rev := e.StateRevision()
		srv.MovementTestClock(10)
		e.StopTranslation()
		flush(10)
		if next, id, _ := e.Golem_MovementPublication(); seq != next || id != barrier || e.StateRevision() != rev {
			t.Fatal("idle stop generated another publication", seq, next, barrier, id)
		}
		srv.MovementTestClock(12)
		e.SetYaw(60)
		flush(12)
		if p, ok := history.Sample(200); !ok || p.X != held || p.Y != 1 || math.Abs(p.QY-.5) > 1e-8 {
			t.Fatal("turning during a hold", p, last)
		}
		srv.MovementTestClock(16)
		e.SetPosition(3, 1)
		flush(16)
		if p, ok := history.Sample(210); !ok || p.X != held {
			t.Fatal("moved before the first restart step", p, last)
		}
		if p, ok := history.Sample(16 * (1000.0 / 60)); !ok || math.Abs(p.X-3) > 1e-8 {
			t.Fatal("restart", p, last)
		}
		srv.MovementTestClock(17)
		e.StopTranslation()
		flush(17)
		if _, id, _ := e.Golem_MovementPublication(); id == barrier || last.StopTick != 17 {
			t.Fatal("missing second stop", last)
		}
	}
}

func TestStopLifetime(t *testing.T) {
	for _, timed := range []bool{false, true} {
		cfg := config(t)
		cfg.SendMovementSamples = timed
		srv, _ := server.NewServer(cfg)
		e := new(server.SyncedPaced)
		if err := srv.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		srv.MovementTestClock(1)
		e.StopTranslation()
		// Readback before the flush corrects the hold even without wire ticks.
		e.SetPosition(2.5, 1)
		e.FlushDelta()
		rev := e.StateRevision()
		seq, barrier, _ := e.Golem_MovementPublication()
		for tick := uint64(2); tick <= 30; tick++ {
			srv.MovementTestClock(tick)
			e.StopTranslation()
			e.FlushDelta()
		}
		if next, id, _ := e.Golem_MovementPublication(); e.StateRevision() != rev || seq != next || barrier != id {
			t.Fatal("repeated stops republished the hold", timed, rev, e.StateRevision(), seq, next, barrier, id)
		}
		e.SetPosition(3, 4)
		e.StopTranslation()
		if e.StateRevision() != rev+2 {
			t.Fatal("stop after real motion was skipped", timed)
		}
		e.ResetMovementInterpolation()
		rev = e.StateRevision()
		e.StopTranslation()
		if e.StateRevision() != rev+1 {
			t.Fatal("stop after teleport was skipped", timed)
		}
	}
}

func TestStopAnchorRetiresAfterRestart(t *testing.T) {
	srv, _ := server.NewServer(config(t))
	e := new(server.SyncedPaced)
	if err := srv.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	srv.MovementTestClock(1)
	e.SetPosition(2, 3)
	e.StopTranslation()
	e.FlushDelta()
	_, barrier, _ := e.Golem_MovementPublication()
	check := func(stop uint64) {
		t.Helper()
		var u server.EntityUpdate
		raw, err := registry.ReplicationFull(e, false)
		if err != nil || u.Unmarshal(raw) != nil || u.StopTick != stop || u.MovementReset != 0 {
			t.Fatal(err, u)
		}
		if _, id, _ := e.Golem_MovementPublication(); id != barrier {
			t.Fatal("barrier changed")
		}
	}
	for tick := uint64(2); tick <= 32; tick++ {
		srv.MovementTestClock(tick)
		e.SetYaw(float32(tick))
		e.ForceRotationSample()
		e.FlushDelta()
	}
	check(1)
	srv.MovementTestClock(500)
	e.SetPosition(3, 3)
	e.ForceMovementSample()
	e.FlushDelta()
	check(1)
	for tick := uint64(501); tick <= 515; tick++ {
		srv.MovementTestClock(tick)
		e.SetPosition(float32(tick), 3)
		e.ForceMovementSample()
		e.FlushDelta()
		check(1)
	}
	// Publication 16 still carries the anchor. The next change retires it
	// before serialization, without changing the reliable barrier.
	srv.MovementTestClock(516)
	e.SetPosition(516, 3)
	check(0)
	e.ForceMovementSample()
	e.FlushDelta()
	check(0)
}
