using System;

namespace GolemEngine.Unity
{
    /// <summary>A shared monotonic render timeline in estimated server milliseconds.</summary>
    public sealed class PlaybackClock
    {
        private double _lastSample = double.NegativeInfinity;
        private double _lastNow = double.NegativeInfinity;
        private double _playback;
        private double _lateSample, _lateAt, _lateDelay;
        public double IntervalMs { get; set; }
        public double DelayMs { get; private set; } = 70;

        public PlaybackClock(double intervalMs = 50) { IntervalMs = intervalMs; }

        public void Reset()
        {
            DelayMs = 70;
            _lastSample = _lastNow = double.NegativeInfinity;
            _playback = _lateDelay = 0;
        }

        internal static bool Finite(double value) => !double.IsNaN(value) && !double.IsInfinity(value);

        /// <summary>Observe fresh deltas only. Use Apply to exclude baselines and same-entity repairs.</summary>
        public void Observe(double sampleMs, double serverMs)
        {
            if (!Finite(sampleMs) || !Finite(serverMs)) return;
            double interval = Interval;
            if (serverMs - sampleMs > Math.Max(120, 3 * interval + 10)) return;
            double gap = sampleMs - _lastSample;
            if (gap <= 3 * interval + 1) interval = Math.Max(interval, gap);
            if (gap > 0) _lastSample = sampleMs;
            // Two distinct late reports, separated in arrival time. One burst counts once.
            double want = Math.Min(120, interval + 10 + Math.Max(0, serverMs - sampleMs));
            if (want <= 70) return;
            double elapsed = serverMs - _lateAt;
            if (_lateDelay != 0 && elapsed <= Math.Max(100, 3 * Interval + 1))
            {
                if (sampleMs == _lateSample || elapsed < Interval / 2) return;
                DelayMs = Math.Max(DelayMs, Math.Min(want, _lateDelay));
            }
            _lateSample = sampleMs;
            _lateAt = serverMs;
            _lateDelay = want;
        }

        internal double Interval => IntervalMs > 0 && Finite(IntervalMs) ? IntervalMs : 50;

        /// <summary>Apply one callback. A zero time seeds an untimed pose. Timed baselines continue history.</summary>
        public bool Apply(MovementInterpolator history, MovementSample s, bool baseline, double serverMs)
            => history.ApplyUpdate(s, baseline, serverMs, this);

        /// <summary>Slow playback by at most 10% to build headroom. Release headroom at 10 ms per second.</summary>
        public double Advance(double serverMs)
        {
            if (!Finite(serverMs) || serverMs <= _lastNow) return _playback;
            if (double.IsNegativeInfinity(_lastNow)) _playback = serverMs - DelayMs;
            else
            {
                DelayMs = Math.Max(70, DelayMs - (serverMs - _lastNow) * 0.01);
                _playback = Math.Max(_playback + (serverMs - _lastNow) * 0.9, serverMs - DelayMs);
            }
            _lastNow = serverMs;
            return _playback;
        }
    }

    /// <summary>Server milliseconds, world units per second and an XYZW quaternion. Zero rotation means identity.</summary>
    public struct MovementSample
    {
        public double TimeMs;
        public double X, Y, Z;
        public double VX, VY, VZ;
        public double QX, QY, QZ, QW;
        public bool HasVelocity;
    }

    /// <summary>One fixed history per visible entity. Reset on a discontinuity.</summary>
    public sealed class MovementInterpolator
    {
        private readonly MovementSample[] _ring = new MovementSample[16];
        private int _first, _count;
        private MovementSample _last, _correction;
        private bool _rendered, _correcting;

        public void Reset()
        {
            _first = _count = 0;
            _rendered = _correcting = false;
        }

        private ref MovementSample At(int i) => ref _ring[(_first + i) & 15];

        private static void Normalize(ref MovementSample q)
        {
            double n = Math.Sqrt(q.QX*q.QX + q.QY*q.QY + q.QZ*q.QZ + q.QW*q.QW);
            if (!PlaybackClock.Finite(n) || n < 1e-12)
            {
                q.QX = q.QY = q.QZ = 0;
                q.QW = 1;
                return;
            }
            q.QX /= n; q.QY /= n; q.QZ /= n; q.QW /= n;
        }

        private static void Mix(ref MovementSample q, in MovementSample b, double t)
        {
            double u = 1 - t;
            if (q.QX*b.QX + q.QY*b.QY + q.QZ*b.QZ + q.QW*b.QW < 0) t = -t;
            q.QX = u*q.QX + t*b.QX; q.QY = u*q.QY + t*b.QY;
            q.QZ = u*q.QZ + t*b.QZ; q.QW = u*q.QW + t*b.QW;
            Normalize(ref q);
        }

        private static void Compose(ref MovementSample result, MovementSample a, MovementSample b, bool inverse)
        {
            if (inverse) { b.QX = -b.QX; b.QY = -b.QY; b.QZ = -b.QZ; }
            result.QX = a.QW*b.QX + a.QX*b.QW + a.QY*b.QZ - a.QZ*b.QY;
            result.QY = a.QW*b.QY - a.QX*b.QZ + a.QY*b.QW + a.QZ*b.QX;
            result.QZ = a.QW*b.QZ + a.QX*b.QY - a.QY*b.QX + a.QZ*b.QW;
            result.QW = a.QW*b.QW - a.QX*b.QX - a.QY*b.QY - a.QZ*b.QZ;
        }

        private static bool Valid(in MovementSample s) =>
            PlaybackClock.Finite(s.TimeMs) && PlaybackClock.Finite(s.X) &&
            PlaybackClock.Finite(s.Y) && PlaybackClock.Finite(s.Z) &&
            (!s.HasVelocity || (PlaybackClock.Finite(s.VX) && PlaybackClock.Finite(s.VY) && PlaybackClock.Finite(s.VZ)));

        internal bool ApplyUpdate(MovementSample s, bool baseline, double serverMs, PlaybackClock clock)
        {
            if (!Valid(s) || s.TimeMs < 0) return false;
            if (s.TimeMs == 0)
            {
                Seed(s, 0, true);
                return true;
            }
            bool fresh = true;
            if (_count > 0)
            {
                ref var prev = ref At(_count - 1);
                fresh = s.TimeMs > prev.TimeMs;
                double interval = clock.Interval;
                // Keep the rendered frame for correction if the first timed step is late.
                if (prev.TimeMs == 0) prev.TimeMs = s.TimeMs - interval;
                else if (s.TimeMs - prev.TimeMs > Math.Max(170, 3 * interval + 1) && IdleRestart(s, interval))
                    Seed(prev, s.TimeMs - interval, false);
            }
            if (!Insert(s)) return false;
            if (fresh && !baseline) clock.Observe(s.TimeMs, serverMs);
            return true;
        }

        // Keep the full span if the displacement exceeds two known steps.
        private bool IdleRestart(in MovementSample s, double interval)
        {
            var p = Endpoint(_count - 1);
            double speed2 = p.VX*p.VX + p.VY*p.VY + p.VZ*p.VZ;
            if (s.HasVelocity) speed2 = Math.Max(speed2, s.VX*s.VX + s.VY*s.VY + s.VZ*s.VZ);
            double dx = s.X - p.X, dy = s.Y - p.Y, dz = s.Z - p.Z, span = 2 * interval / 1000;
            return speed2 == 0 || dx*dx + dy*dy + dz*dz <= speed2 * span * span;
        }

        private void Seed(MovementSample s, double time, bool reset)
        {
            if (reset) Reset();
            s.TimeMs = time;
            s.HasVelocity = true;
            s.VX = s.VY = s.VZ = 0;
            Insert(s);
        }

        /// <summary>Copy an authoritative sample. Same-time writes replace the endpoint.</summary>
        public bool Push(MovementSample s) => Valid(s) && Insert(s);

        private bool Insert(MovementSample s)
        {
            double latest = _count > 0 ? At(_count - 1).TimeMs : double.NegativeInfinity;
            if (s.TimeMs < latest) return false;
            if (s.TimeMs > latest)
            {
                if (_count == 16) _first = (_first + 1) & 15;
                else _count++;
            }
            Normalize(ref s);
            At(_count - 1) = s;
            // Derived tangents and same-time replacements can also revise the rendered segment.
            if (_rendered && (_last.TimeMs > At(Math.Max(0, _count - 3)).TimeMs || _count == 1))
            {
                var actual = Evaluate(_last.TimeMs);
                _correction = _last;
                _correction.X -= actual.X;
                _correction.Y -= actual.Y;
                _correction.Z -= actual.Z;
                Compose(ref _correction, _last, actual, true);
                _correcting = _correction.X != 0 || _correction.Y != 0 || _correction.Z != 0 ||
                    Math.Abs(_correction.QW) < 1 - 1e-14;
            }
            return true;
        }

        private MovementSample Endpoint(int i)
        {
            var s = At(i);
            if (s.HasVelocity) return s;
            ref var a = ref At(Math.Max(0, i - 1));
            ref var b = ref At(Math.Min(i + 1, _count - 1));
            double scale = b.TimeMs > a.TimeMs ? 1000 / (b.TimeMs - a.TimeMs) : 0;
            s.VX = (b.X - a.X) * scale; s.VY = (b.Y - a.Y) * scale; s.VZ = (b.Z - a.Z) * scale;
            return s;
        }

        // Limit tangents at stops and reversals.
        private static double Hermite(double a, double b, double va, double vb, double span, double t)
        {
            double d = b - a;
            if (d == 0) return a;
            double ca = Math.Min(3, Math.Max(0, va * span / d));
            double cb = Math.Min(3, Math.Max(0, vb * span / d));
            return a + d * t * (ca + t * (3 - 2*ca - cb + t * (ca + cb - 2)));
        }

        private MovementSample Evaluate(double ms)
        {
            int i = _count - 1;
            while (i > 0 && At(i).TimeMs > ms) i--;
            var a = Endpoint(i);
            if (ms > a.TimeMs)
            {
                if (i == _count - 1)
                {
                    double age = ms - a.TimeMs;
                    double dt = age > 50 ? 0.05 * Math.Exp((50 - age) / 50) : age / 1000;
                    a.X += dt * a.VX; a.Y += dt * a.VY; a.Z += dt * a.VZ;
                }
                else
                {
                    var b = Endpoint(i + 1);
                    double span = (b.TimeMs - a.TimeMs) / 1000;
                    double t = (ms - a.TimeMs) / (b.TimeMs - a.TimeMs);
                    a.X = Hermite(a.X, b.X, a.VX, b.VX, span, t);
                    a.Y = Hermite(a.Y, b.Y, a.VY, b.VY, span, t);
                    a.Z = Hermite(a.Z, b.Z, a.VZ, b.VZ, span, t);
                    Mix(ref a, b, t);
                }
            }
            a.TimeMs = ms;
            a.HasVelocity = false;
            a.VX = a.VY = a.VZ = 0;
            return a;
        }

        /// <summary>Evaluate position and rotation without allocating. Returns false until a sample arrives.</summary>
        public bool Sample(double ms, out MovementSample pose)
        {
            pose = default;
            if (_count == 0 || !PlaybackClock.Finite(ms)) return false;
            pose = Evaluate(ms);
            if (_correcting)
            {
                double weight = Math.Exp(-Math.Max(0, ms - _correction.TimeMs) / 50);
                if (weight < 0.001) _correcting = false;
                else
                {
                    pose.X += _correction.X * weight;
                    pose.Y += _correction.Y * weight;
                    pose.Z += _correction.Z * weight;
                    var delta = new MovementSample { QW = 1 };
                    Mix(ref delta, _correction, weight);
                    Compose(ref pose, delta, pose, false);
                }
            }
            _last = pose;
            _rendered = true;
            return true;
        }
    }
}
