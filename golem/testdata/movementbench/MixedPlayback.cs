// Replay actual generated manager callbacks. Decode once outside the timed loop.
// Every visible entity follows the same trace with its own fixed-size history.
using System;
using System.Collections.Generic;
using System.Runtime.InteropServices;
using System.IO;
using System.Linq;
using Generated;
using GolemEngine.Unity;

class MixedPlayback
{
#if ORIGINAL
    struct Frame { public MovementSample Pose; public bool Baseline; }
#else
    readonly struct Frame
    {
        public readonly MovementFrame Value;
        public Frame(MovementFrame f) => Value = f;
    }
#endif

    static List<Frame>[] Decode(string file)
    {
        var trace = Enumerable.Range(0, 123).Select(_ => new List<Frame>()).ToArray();
        var manager = new EntityManager();
        int tick = 0;
#if ORIGINAL
        manager.OnMovement((e, sample, batch, mask, baseline) =>
        {
            var m = (SyncedMover)e;
            var s = new MovementSample { X = m.PosX, TimeMs = sample * (1000.0 / 60) };
#if QUATERNION
            s.QY = m.Ry; s.QW = m.Rw;
#else
#if EULER
            double yaw = m.Ry;
#else
            double yaw = m.Yaw;
#endif
            s.QY = Math.Sin(yaw * Math.PI / 360);
            s.QW = Math.Cos(yaw * Math.PI / 360);
#endif
            trace[tick].Add(new Frame { Pose = s, Baseline = baseline });
        });
#else
        manager.OnMovementFrame((e, frame) => trace[tick].Add(new Frame(frame)));
#endif
        foreach (var row in File.ReadLines(file).Select(line => line.Split(' ')).OrderBy(r => int.Parse(r[0])))
        {
            tick = int.Parse(row[0]);
            var batch = ulong.Parse(row[1]);
            var data = Convert.FromHexString(row[3]);
            if (row[2] == "-") manager.ApplyTimedUpdate(EntityUpdate.Decode(data), batch);
            else manager.ApplyTimedCompactUpdate(data, 0, data.Length, batch, ulong.Parse(row[2]));
        }
        return trace;
    }

    [DllImport("libc")]
    static extern int clock_gettime(int id, out Timespec time);
    [StructLayout(LayoutKind.Sequential)]
    struct Timespec { public long Seconds, Nanos; }
    static double CpuMs()
    {
        if (clock_gettime(3, out var time) != 0) throw new Exception("thread CPU clock");
        return time.Seconds * 1000.0 + time.Nanos / 1e6;
    }

    static void Run(string name, List<Frame>[] trace, int n, int fps)
    {
        var clock = new PlaybackClock();
        var histories = new MovementInterpolator[n];
        long begin = GC.GetAllocatedBytesForCurrentThread();
        for (int i = 0; i < n; i++) histories[i] = new MovementInterpolator();
        long bytes = (GC.GetAllocatedBytesForCurrentThread() - begin) / n;
        double last = 0, peak = 0, lastY = 0, lastW = 1;
        int stationary = 0, held = 0;
        double cpu = 0;
        long allocated = 0;
        for (int tick = 1; tick <= 120; tick++)
        {
            if (tick == 61)
            {
                cpu = CpuMs();
                allocated = GC.GetAllocatedBytesForCurrentThread();
            }
            double now = tick * 1000.0 / 60;
            foreach (var frame in trace[tick])
                foreach (var history in histories)
#if ORIGINAL
                    clock.Apply(history, frame.Pose, frame.Baseline, now);
#else
                    clock.ApplyFrame(history, frame.Value, 60, now);
#endif
            for (int j = 0; j < fps / 60; j++)
            {
                double ms = clock.Advance(now + j * 1000.0 / fps);
                MovementSample pose = default;
                foreach (var history in histories)
                    if (!history.Sample(ms, out pose)) throw new Exception("missing pose");
                if (tick > 60)
                {
                    if (Math.Abs(pose.X - last) < 1e-8) stationary++;
                    if (Math.Abs(pose.QY * lastW - lastY * pose.QW) < 1e-8) held++;
                    peak = Math.Max(peak, Math.Abs(pose.X - last) * fps);
                }
                last = pose.X; lastY = pose.QY; lastW = pose.QW;
            }
        }
        allocated = GC.GetAllocatedBytesForCurrentThread() - allocated;
        cpu = CpuMs() - cpu;
        Console.WriteLine($"client,{name},{n},{fps},{cpu*1000/fps:F3},{bytes},{allocated},{stationary},{peak:F6},{held}");
#if !ORIGINAL
        if (allocated != 0) throw new Exception("steady-state allocations");
        var scenario = name.Split('-');
        if (scenario[0] == "0" && (stationary != fps || peak != 0)) throw new Exception("unexpected translation");
        if (scenario[1] == "0" && held != fps) throw new Exception("unexpected rotation");
        // The fixed loss and reordering traces stay within the playback buffer.
        if (scenario[0] != "0" && (stationary != 0 || !double.IsFinite(peak) || Math.Abs(peak - 4.7) > 0.0003))
            throw new Exception($"translation regression {name} {fps} FPS, {stationary} holds, peak {peak}");
        if (scenario[1] != "0" && held != 0)
            throw new Exception($"rotation regression {name} {fps} FPS, {held} holds");
#endif
    }

    static void Main()
    {
        foreach (string file in Directory.GetFiles(".", "*.trace").OrderBy(s => s))
        {
            var trace = Decode(file);
            foreach (int n in new[] { 100, 500, 1000 })
                foreach (int fps in new[] { 60, 120, 240 })
                    Run(Path.GetFileNameWithoutExtension(file), trace, n, fps);
        }
    }
}
