package codegen

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMovementInterpolationConsumer(t *testing.T) {
	dir := t.TempDir()
	for _, source := range []string{"../golem-unity/Runtime/Client/MovementInterpolator.cs", "../internal/netwire/testdata/movement.csv"} {
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		writeConsumerFile(t, dir, filepath.Base(source), string(data))
	}
	writeConsumerFile(t, dir, "movement.csproj", `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework><OutputType>Exe</OutputType><LangVersion>9.0</LangVersion></PropertyGroup></Project>`)
	writeConsumerFile(t, dir, "Program.cs", movementTraceConsumer)
	runConsumer(t, dir, "dotnet", "run", "-c", "Release")
}

const movementTraceConsumer = `using System;
using System.IO;
using System.Globalization;
using GolemEngine.Unity;

var m = new MovementInterpolator();
var peer = new MovementInterpolator();
var c = new PlaybackClock();
foreach (var line in File.ReadLines("movement.csv"))
{
    if (line.StartsWith("#")) continue;
    var fields = line.Split(',');
    double N(int i) => double.Parse(fields[i], CultureInfo.InvariantCulture);
    void Check(double x, int i)
    {
        if (!(Math.Abs(x - N(i)) < 1e-8)) throw new Exception(line + " got " + x);
    }
    switch (fields[0])
    {
        case "reset": m.Reset(); peer.Reset(); break;
        case "clock": c.IntervalMs = N(1); c.Reset(); break;
        case "peer":
        case "apply":
            if (!(fields[0] == "peer" ? peer : m).ApplyPosition(new MovementSample {
                TimeMs = N(1), X = N(2), HasVelocity = fields.Length > 6, VX = fields.Length > 6 ? N(6) : 0
            }, N(3) != 0, N(4), c)) throw new Exception(line);
            Check(c.DelayMs, 5); break;
        case "stale-frame":
        case "frame":
            var frame = new MovementFrame { SampleTick = (ulong)N(1), ChangedMask = (ulong)N(4),
                StopTick = (ulong)N(6), StopX = N(7), Baseline = N(8) != 0 };
            frame.Select(1, 2, (ulong)N(5));
            frame.Pose.X = N(2);
            frame.Yaw(N(3));
            if (fields.Length > 9) { frame.Pose.HasVelocity = true; frame.Pose.VX = N(9); }
            if (c.ApplyFrame(m, frame, 1000, N(1)) != (fields[0] == "frame")) throw new Exception(line);
            break;
        case "euler":
            var rotation = new MovementFrame();
            rotation.Euler(N(1), N(2), N(3));
            Check(rotation.Pose.QX, 4); Check(rotation.Pose.QY, 5); Check(rotation.Pose.QZ, 6); Check(rotation.Pose.QW, 7);
            rotation.Quaternion(2*N(4), 2*N(5), 2*N(6), 2*N(7));
            Check(rotation.Pose.QX, 4); Check(rotation.Pose.QY, 5); Check(rotation.Pose.QZ, 6); Check(rotation.Pose.QW, 7);
            break;
        case "push":
            bool has = fields[3] != "-";
            if (!m.Push(new MovementSample { TimeMs = N(1), X = N(2), HasVelocity = has,
                Y = fields.Length > 6 ? N(6) : 0, Z = fields.Length > 6 ? N(7) : 0,
                QX = fields.Length > 6 ? N(8) : 0, QY = fields.Length > 6 ? N(9) : 0,
                VX = has ? N(3) : 0, QZ = N(4), QW = N(5) })) throw new Exception(line);
            break;
        case "reject":
            if (m.Push(new MovementSample { TimeMs = N(1), X = N(2) })) throw new Exception(line);
            break;
        case "frames":
            for (int i = 0; i < N(2); i++)
            {
                double ms = c.Advance(N(1) + i * 1000.0 / 120);
                double want = N(3) + i * N(4);
                if (!m.Sample(ms, out var pose) || !(Math.Abs(pose.X - want) < 1e-8))
                    throw new Exception(line + " frame " + i + " got " + pose.X + " want " + want);
            }
            break;
        case "sample":
            if (!m.Sample(N(1), out var s)) throw new Exception(line);
            Check(s.X, 2); Check(s.QZ, 3);
            if (fields.Length > 4) { Check(s.Y, 4); Check(s.Z, 5); Check(s.QX, 6); Check(s.QY, 7); Check(s.QW, 8); }
            break;
        case "observe": c.Observe(N(1), N(2)); Check(c.DelayMs, 3); break;
        case "advance": Check(c.Advance(N(1)), 2); break;
        default: throw new Exception(line);
    }
}

var start = GC.GetAllocatedBytesForCurrentThread();
for (int i = 1; i <= 10000; i++)
{
    c.ApplyFrame(m, new MovementFrame { SampleTick = (ulong)i, PositionTick = (ulong)i, RotationTick = (ulong)i,
        HasPosition = true, HasRotation = true, Pose = new MovementSample { X = i, QY = i, QW = 1 } }, 20, i * 50);
    m.Sample(c.Advance(i * 50), out _);
}
if (GC.GetAllocatedBytesForCurrentThread() != start) throw new Exception("steady-state allocations");
`
