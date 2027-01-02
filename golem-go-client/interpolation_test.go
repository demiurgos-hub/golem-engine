package golemclient

import (
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

func TestMovementTrace(t *testing.T) {
	data, err := os.ReadFile("../internal/netwire/testdata/movement.csv")
	if err != nil {
		t.Fatal(err)
	}
	var m, peer MovementInterpolator
	var c PlaybackClock
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		f := strings.Split(strings.TrimSpace(line), ",")
		n := func(i int) float64 {
			x, err := strconv.ParseFloat(f[i], 64)
			if err != nil {
				t.Fatal(err)
			}
			return x
		}
		check := func(actual float64, i int) {
			if !(math.Abs(actual-n(i)) < 1e-8) {
				t.Fatalf("%s: got %v", line, actual)
			}
		}
		switch f[0] {
		case "reset":
			m.Reset()
			peer.Reset()
		case "clock":
			c.IntervalMs = n(1)
			c.Reset()
		case "apply", "peer":
			history := &m
			if f[0] == "peer" {
				history = &peer
			}
			s := MovementSample{TimeMs: n(1), X: n(2)}
			if len(f) > 6 {
				s.HasVelocity, s.VX = true, n(6)
			}
			if !c.applyPosition(history, s, n(3) != 0, n(4), false) {
				t.Fatal(line)
			}
			check(c.DelayMs(), 5)
		case "frame", "stale-frame":
			frame := MovementFrame{SampleTick: uint64(n(1)), ChangedMask: uint64(n(4)), StopTick: uint64(n(6)), StopX: n(7), Baseline: n(8) != 0}
			frame.Select(1, 2, uint64(n(5)))
			frame.Pose.X = n(2)
			frame.Yaw(n(3))
			if len(f) > 9 {
				frame.Pose.HasVelocity, frame.Pose.VX = true, n(9)
			}
			if c.ApplyFrame(&m, frame, 1000, n(1)) != (f[0] == "frame") {
				t.Fatal(line)
			}
		case "euler":
			var frame MovementFrame
			frame.Euler(n(1), n(2), n(3))
			check(frame.Pose.QX, 4)
			check(frame.Pose.QY, 5)
			check(frame.Pose.QZ, 6)
			check(frame.Pose.QW, 7)
			frame.Quaternion(2*n(4), 2*n(5), 2*n(6), 2*n(7))
			check(frame.Pose.QX, 4)
			check(frame.Pose.QY, 5)
			check(frame.Pose.QZ, 6)
			check(frame.Pose.QW, 7)
		case "push":
			s := MovementSample{TimeMs: n(1), X: n(2), QZ: n(4), QW: n(5), HasVelocity: f[3] != "-"}
			if len(f) > 6 {
				s.Y, s.Z, s.QX, s.QY = n(6), n(7), n(8), n(9)
			}
			if s.HasVelocity {
				s.VX = n(3)
			}
			if !m.Push(s) {
				t.Fatal(line)
			}
		case "reject":
			if m.Push(MovementSample{TimeMs: n(1), X: n(2)}) {
				t.Fatal(line)
			}
		case "frames":
			for i := range int(n(2)) {
				ms := c.Advance(n(1) + float64(i)*1000/120)
				p, ok := m.Sample(ms)
				want := n(3) + float64(i)*n(4)
				if !ok || !(math.Abs(p.X-want) < 1e-8) {
					t.Fatalf("%s frame %d at %g: got %g, want %g", line, i, ms, p.X, want)
				}
			}
		case "sample":
			p, ok := m.Sample(n(1))
			if !ok {
				t.Fatal(line)
			}
			check(p.X, 2)
			check(p.QZ, 3)
			if len(f) > 4 {
				check(p.Y, 4)
				check(p.Z, 5)
				check(p.QX, 6)
				check(p.QY, 7)
				check(p.QW, 8)
			}
		case "observe":
			c.Observe(n(1), n(2))
			check(c.DelayMs(), 3)
		case "advance":
			check(c.Advance(n(1)), 2)
		default:
			if !strings.HasPrefix(line, "#") {
				t.Fatal(line)
			}
		}
	}
}

func TestMovementPlaybackStorage(t *testing.T) {
	var m MovementInterpolator
	if _, ok := m.Sample(0); ok {
		t.Fatal("empty history")
	}
	for i := range 20 {
		m.Push(MovementSample{TimeMs: float64(i), X: float64(i)})
	}
	if s, _ := m.Sample(0); s.X != 4 {
		t.Fatal("oldest", s)
	}
	if m.Push(MovementSample{TimeMs: 20, X: math.NaN()}) {
		t.Fatal("NaN accepted")
	}
	i := 20.0
	if n := testing.AllocsPerRun(1000, func() { m.Push(MovementSample{TimeMs: i, X: i}); m.Sample(i - 0.5); i++ }); n != 0 {
		t.Fatal(n)
	}
	var clock PlaybackClock
	if n := testing.AllocsPerRun(1000, func() {
		i += 50
		clock.ApplyFrame(&m, MovementFrame{HasPosition: true, HasRotation: true, SampleTick: uint64(i), PositionTick: uint64(i), RotationTick: uint64(i), Pose: MovementSample{X: i}}, 1000, i)
		m.Sample(clock.Advance(i))
	}); n != 0 {
		t.Fatal(n)
	}
}

func BenchmarkMovementPlayback(b *testing.B) {
	var m MovementInterpolator
	b.ReportAllocs()
	b.ReportMetric(float64(unsafe.Sizeof(m)), "bytes/entity")
	for i := 0; i < b.N; i++ {
		ms := float64(i) * 50
		m.Push(MovementSample{TimeMs: ms, X: float64(i)})
		m.Sample(ms - 70)
	}
}
