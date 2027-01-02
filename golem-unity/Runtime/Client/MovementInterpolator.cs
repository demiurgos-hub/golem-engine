using System;

namespace GolemEngine.Unity
{
    /// <summary>A shared monotonic render timeline in estimated server milliseconds.</summary>
    public sealed class PlaybackClock
    {
        private struct Cadence
        {
            public double Last, LateSample, LateAt, LateDelay;
        }
        private Cadence _position = new Cadence { Last = double.NegativeInfinity };
        private Cadence _rotation = new Cadence { Last = double.NegativeInfinity };
        private double _lastNow = double.NegativeInfinity;
        private double _playback;
        public double IntervalMs { get; set; }
        public double DelayMs { get; private set; } = 70;

        public PlaybackClock(double intervalMs = 50) { IntervalMs = intervalMs; }

        public void Reset()
        {
            DelayMs = 70;
            _position = _rotation = new Cadence { Last = double.NegativeInfinity };
            _lastNow = double.NegativeInfinity;
            _playback = 0;
        }

        internal static bool Finite(double value) => !double.IsNaN(value) && !double.IsInfinity(value);

        /// <summary>Observe fresh deltas only. Use ApplyFrame to exclude baselines and same-entity repairs.</summary>
        public void Observe(double sampleMs, double serverMs) => Observe(ref _position, sampleMs, serverMs);
        internal void ObserveRotation(double sampleMs, double serverMs) => Observe(ref _rotation, sampleMs, serverMs);

        private void Observe(ref Cadence track, double sampleMs, double serverMs)
        {
            if (!Finite(sampleMs) || !Finite(serverMs)) return;
            double interval = Interval;
            if (serverMs - sampleMs > Math.Max(120, 3 * interval + 10)) return;
            double gap = sampleMs - track.Last;
            if (gap <= 3 * interval + 1) interval = Math.Max(interval, gap);
            if (gap > 0) track.Last = sampleMs;
            // Two distinct late reports, separated in arrival time. One burst counts once.
            double want = Math.Min(120, interval + 10 + Math.Max(0, serverMs - sampleMs));
            if (want <= 70) return;
            double elapsed = serverMs - track.LateAt;
            if (track.LateDelay != 0 && elapsed <= Math.Max(100, 3 * Interval + 1))
            {
                if (sampleMs == track.LateSample || elapsed < Interval / 2) return;
                DelayMs = Math.Max(DelayMs, Math.Min(want, track.LateDelay));
            }
            track.LateSample = sampleMs;
            track.LateAt = serverMs;
            track.LateDelay = want;
        }

        internal double Interval => IntervalMs > 0 && Finite(IntervalMs) ? IntervalMs : 50;

        /// <summary>Apply a generated frame using the simulation tick rate and estimated server milliseconds.</summary>
        public bool ApplyFrame(MovementInterpolator history, in MovementFrame frame, double tickRate, double serverMs)
            => tickRate > 0 && Finite(tickRate) && history.ApplyFrame(frame, 1000 / tickRate, serverMs, this);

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

    /// <summary>Generated movement callback with original source ticks and a normalized XYZW rotation.</summary>
    public struct MovementFrame
    {
        public ulong SampleTick, BatchTick, ChangedMask, PositionTick, RotationTick, StopTick;
        public double StopX, StopY, StopZ;
        public bool Baseline, HasPosition, HasRotation;
        public MovementSample Pose;

        public void Select(ulong position, ulong rotation, ulong lag)
        {
            HasPosition = ChangedMask == 0 || (ChangedMask & position) != 0;
            HasRotation = rotation != 0 && (ChangedMask == 0 || (ChangedMask & rotation) != 0);
            PositionTick = RotationTick = SampleTick;
            ulong age = lag >> 1;
            if (age > SampleTick) return;
            if ((lag & 1) == 1) RotationTick -= age;
            else PositionTick -= age;
        }

        public void Yaw(double y)
        {
            Pose.QX = Pose.QZ = 0;
            Pose.QY = Math.Sin(y * Math.PI / 360);
            Pose.QW = Math.Cos(y * Math.PI / 360);
        }

        // Unity applies extrinsic rotations in Z, X, Y order.
        public void Euler(double x, double y, double z)
        {
            const double k = Math.PI / 360;
            double sx = Math.Sin(x*k), cx = Math.Cos(x*k), sy = Math.Sin(y*k), cy = Math.Cos(y*k);
            double sz = Math.Sin(z*k), cz = Math.Cos(z*k);
            Quaternion(cy*sx*cz+sy*cx*sz, sy*cx*cz-cy*sx*sz, cy*cx*sz-sy*sx*cz, cy*cx*cz+sy*sx*sz);
        }

        public void Quaternion(double x, double y, double z, double w)
        {
            Pose.QX = x; Pose.QY = y; Pose.QZ = z; Pose.QW = w;
            MovementInterpolator.Normalize(ref Pose);
        }
    }

    /// <summary>Two fixed histories per visible entity. Reset on a discontinuity.</summary>
    public sealed class MovementInterpolator
    {
        private struct PositionKey
        {
            public double TimeMs, X, Y, Z, VX, VY, VZ;
            public bool HasVelocity, Stop;
            public MovementSample Sample() => new MovementSample { TimeMs = TimeMs, X = X, Y = Y, Z = Z,
                VX = VX, VY = VY, VZ = VZ, HasVelocity = HasVelocity, QW = 1 };
        }

        private struct RotationKey
        {
            public double TimeMs, X, Y, Z, W;
        }

        private readonly PositionKey[] _ring = new PositionKey[16];
        private readonly RotationKey[] _rotations = new RotationKey[16];
        private int _rotFirst, _rotCount;
        private MovementSample _rotCorrection;
        private bool _rotCorrecting, _rotRendered;
        private double _holdingFrom;
        private int _first, _count;
        private MovementSample _last, _correction;
        private bool _rendered, _correcting;

        public void Reset()
        {
            _rotFirst = _rotCount = _first = _count = 0;
            _holdingFrom = 0;
            _rotCorrecting = _rotRendered = false;
            _rendered = _correcting = false;
        }

        private ref PositionKey At(int i) => ref _ring[(_first + i) & 15];

        internal static void Normalize(ref MovementSample q)
        {
            double n = Math.Sqrt(q.QX*q.QX + q.QY*q.QY + q.QZ*q.QZ + q.QW*q.QW);
            if (!PlaybackClock.Finite(n) || n < 1e-12)
            {
                q.QX = q.QY = q.QZ = 0;
                q.QW = 1;
                return;
            }
            double inv = 1 / n;
            q.QX *= inv; q.QY *= inv; q.QZ *= inv; q.QW *= inv;
        }

        private static void Mix(ref MovementSample q, double x, double y, double z, double w, double t)
        {
            double u = 1 - t;
            if (q.QX*x + q.QY*y + q.QZ*z + q.QW*w < 0) t = -t;
            q.QX = u*q.QX + t*x; q.QY = u*q.QY + t*y;
            q.QZ = u*q.QZ + t*z; q.QW = u*q.QW + t*w;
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

        internal bool ApplyFrame(in MovementFrame f, double scale, double serverMs, PlaybackClock clock)
        {
            var s = f.Pose;
            if (!Valid(s)) return false;
            if (f.SampleTick == 0 && f.ChangedMask == 0) Reset();
            bool accepted = !f.HasPosition && !f.HasRotation;
            if (f.HasPosition)
            {
                if (f.StopTick > 0 && f.StopTick < f.PositionTick && _count > 0 && f.StopTick * scale >= At(_count - 1).TimeMs)
                    ApplyPosition(new MovementSample { TimeMs = f.StopTick * scale, X = f.StopX, Y = f.StopY, Z = f.StopZ, HasVelocity = true },
                        true, serverMs, clock, true);
                s.TimeMs = f.PositionTick * scale;
                if (s.TimeMs != 0 || _count == 0 || f.SampleTick == 0)
                    accepted = ApplyPosition(s, f.Baseline, serverMs, clock, f.StopTick != 0 && f.StopTick == f.PositionTick);
            }
            if (f.HasRotation)
            {
                if (f.SampleTick == 0) { _rotFirst = _rotCount = 0; _rotCorrecting = _rotRendered = false; }
                s.TimeMs = f.RotationTick * scale;
                if (s.TimeMs != 0 || _rotCount == 0 || f.SampleTick == 0)
                    accepted |= Turn(s, clock, f.Baseline, serverMs);
            }
            return accepted;
        }

        internal bool ApplyPosition(MovementSample s, bool baseline, double serverMs, PlaybackClock clock, bool stop = false)
        {
            if (!Valid(s) || s.TimeMs < 0) return false;
            if (s.TimeMs == 0)
            {
                _count = _first = 0;
                _holdingFrom = 0;
                _correcting = _rendered = false;
                Seed(s, 0);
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
                else if (s.TimeMs - prev.TimeMs > interval &&
                    (prev.Stop || s.TimeMs - prev.TimeMs > Math.Max(170, 3 * interval + 1)) && IdleRestart(s, interval, baseline))
                    Seed(prev.Sample(), s.TimeMs - interval);
            }
            if (!Insert(s, stop)) return false;
            if (fresh && !baseline) clock.Observe(s.TimeMs, serverMs);
            return true;
        }

        // A small physics adjustment can end a stop tick. Compare its speed with
        // the last moving segment before it, without borrowing an older sprint.
        private double PreStopSpeedSquared(double interval)
        {
            double speed2 = 0;
            for (int i = _count - 1; i > 0; i--)
            {
                ref var a = ref At(i - 1);
                ref var b = ref At(i);
                double gap = b.TimeMs - a.TimeMs;
                // Count the step leaving a stop, allowing 1 ms for rounding.
                // A longer gap can include time spent standing still.
                if (a.Stop && gap > interval + 1) break;
                double x = b.X - a.X, y = b.Y - a.Y, z = b.Z - a.Z;
                double scale = 1000 / gap;
                double travel2 = x*x + y*y + z*z;
                speed2 = Math.Max(speed2, travel2 * scale * scale);
                if (a.Stop || (!b.Stop && travel2 > 0)) break;
            }
            return speed2;
        }

        private bool IdleRestart(in MovementSample s, double interval, bool baseline)
        {
            var p = Endpoint(_count - 1);
            double speed2 = p.VX*p.VX + p.VY*p.VY + p.VZ*p.VZ;
            if (s.HasVelocity) speed2 = Math.Max(speed2, s.VX*s.VX + s.VY*s.VY + s.VZ*s.VZ);
            double dx = s.X - p.X, dy = s.Y - p.Y, dz = s.Z - p.Z, span = 2 * interval / 1000;
            if (At(_count - 1).Stop)
            {
                span = 1.25 * interval / 1000;
                if (speed2 == 0) speed2 = PreStopSpeedSquared(interval);
            }
            // An isolated repair gives no evidence that the whole gap was idle.
            if (speed2 == 0) return !baseline;
            return dx*dx + dy*dy + dz*dz <= speed2 * span * span;
        }

        private void Seed(MovementSample s, double time)
        {
            s.TimeMs = time;
            s.HasVelocity = true;
            s.VX = s.VY = s.VZ = 0;
            Insert(s);
        }

        /// <summary>Reject poses older than either track without changing either endpoint.</summary>
        public bool Push(MovementSample s) => Valid(s) && (_rotCount == 0 || s.TimeMs >= Rot(_rotCount - 1).TimeMs) &&
            Insert(s) && Turn(s, null, true, 0);

        private bool Insert(MovementSample s, bool stop = false)
        {
            double latest = _count > 0 ? At(_count - 1).TimeMs : double.NegativeInfinity;
            if (s.TimeMs < latest) return false;
            if (s.TimeMs > latest)
            {
                if (_count == 16) _first = (_first + 1) & 15;
                else _count++;
            }
            if (latest == s.TimeMs && At(_count - 1).Stop) stop = true;
            if (stop)
            {
                s.HasVelocity = true;
                s.VX = s.VY = s.VZ = 0;
            }
            ref var key = ref At(_count - 1);
            if (latest == s.TimeMs && key.X == s.X && key.Y == s.Y && key.Z == s.Z && key.Stop == stop &&
                key.HasVelocity == s.HasVelocity && key.VX == s.VX && key.VY == s.VY && key.VZ == s.VZ) return true;
            key = new PositionKey { TimeMs = s.TimeMs, X = s.X, Y = s.Y, Z = s.Z, VX = s.VX, VY = s.VY, VZ = s.VZ,
                HasVelocity = s.HasVelocity, Stop = stop };
            if (stop)
            {
                // Consume a late stop now so a restart in this batch blends from the hold.
                if (_rendered && _last.TimeMs >= s.TimeMs)
                {
                    _last.X = s.X; _last.Y = s.Y; _last.Z = s.Z;
                    _correcting = false;
                    return true;
                }
                if (_holdingFrom == 0 || s.TimeMs < _holdingFrom) _holdingFrom = s.TimeMs;
            }
            // Derived tangents and same-time replacements can also revise the rendered segment.
            if (_rendered && (_last.TimeMs > At(Math.Max(0, _count - 3)).TimeMs || _count == 1))
            {
                var actual = Evaluate(_last.TimeMs);
                _correction = _last;
                _correction.X -= actual.X;
                _correction.Y -= actual.Y;
                _correction.Z -= actual.Z;
                // Float32 position rounding can change a derived tangent on every report.
                // Keep sub-microunit differences out of the exponential correction loop.
                _correcting = Math.Abs(_correction.X) > 1e-6 || Math.Abs(_correction.Y) > 1e-6 || Math.Abs(_correction.Z) > 1e-6;
            }
            return true;
        }

        private PositionKey Endpoint(int i)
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

        private PositionKey Evaluate(double ms)
        {
            int i = _count - 1;
            while (i > 0 && At(i).TimeMs > ms) i--;
            var a = Endpoint(i);
            if (ms > a.TimeMs)
            {
                if (i == _count - 1)
                {
                    if (a.VX == 0 && a.VY == 0 && a.VZ == 0) return a;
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
                }
            }
            return a;
        }

        private ref RotationKey Rot(int i) => ref _rotations[(_rotFirst + i) & 15];

        private void AdvanceRotation()
        {
            if (_rotCount == 16) _rotFirst = (_rotFirst + 1) & 15;
            else _rotCount++;
        }

        private bool Turn(MovementSample s, PlaybackClock clock, bool baseline, double serverMs)
        {
            Normalize(ref s);
            bool fresh = true;
            if (_rotCount > 0)
            {
                ref var prev = ref Rot(_rotCount - 1);
                if (s.TimeMs < prev.TimeMs) return false;
                fresh = s.TimeMs > prev.TimeMs;
                if (!fresh && ((prev.X == s.QX && prev.Y == s.QY && prev.Z == s.QZ && prev.W == s.QW) ||
                    (prev.X == -s.QX && prev.Y == -s.QY && prev.Z == -s.QZ && prev.W == -s.QW))) return true;
                if (clock != null && fresh)
                {
                    double interval = clock.Interval;
                    if (prev.TimeMs == 0) prev.TimeMs = s.TimeMs - interval;
                    else if (s.TimeMs - prev.TimeMs > Math.Max(170, 3 * interval + 1))
                    {
                        // A new hold preserves the endpoint of the completed turn.
                        if (_rotCount > 1)
                        {
                            double gap = prev.TimeMs - Rot(_rotCount - 2).TimeMs;
                            if (gap <= 3 * interval + 1) interval = Math.Max(interval, gap);
                        }
                        var hold = prev;
                        hold.TimeMs = s.TimeMs - interval;
                        AdvanceRotation();
                        Rot(_rotCount - 1) = hold;
                    }
                }
            }
            if (fresh)
            {
                AdvanceRotation();
                if (!baseline) clock?.ObserveRotation(s.TimeMs, serverMs);
            }
            Rot(_rotCount - 1) = new RotationKey { TimeMs = s.TimeMs, X = s.QX, Y = s.QY, Z = s.QZ, W = s.QW };
            if (_rotRendered && (_rotCount == 1 || _last.TimeMs > Rot(_rotCount - 2).TimeMs))
            {
                _rotCorrection.TimeMs = _last.TimeMs;
                MovementSample actual = default;
                RotationAt(_last.TimeMs, ref actual);
                Compose(ref _rotCorrection, _last, actual, true);
                _rotCorrecting = Math.Abs(_rotCorrection.QW) < 1 - 1e-14;
            }
            return true;
        }

        private void RotationAt(double ms, ref MovementSample pose)
        {
            int i = _rotCount - 1;
            while (i > 0 && Rot(i).TimeMs > ms) i--;
            ref var a = ref Rot(i);
            pose.QX = a.X; pose.QY = a.Y; pose.QZ = a.Z; pose.QW = a.W;
            if (i + 1 == _rotCount || ms <= a.TimeMs) return;
            ref var b = ref Rot(i + 1);
            Mix(ref pose, b.X, b.Y, b.Z, b.W, (ms - a.TimeMs) / (b.TimeMs - a.TimeMs));
        }

        /// <summary>Evaluate position and rotation without allocating. Returns false until a sample arrives.</summary>
        public bool Sample(double ms, out MovementSample pose)
        {
            pose = default;
            if ((_count == 0 && _rotCount == 0) || !PlaybackClock.Finite(ms)) return false;
            pose.TimeMs = ms;
            pose.QW = 1;
            if (_count > 0)
            {
                var p = Evaluate(ms);
                pose.X = p.X; pose.Y = p.Y; pose.Z = p.Z;
            }
            if (_holdingFrom != 0 && ms >= _holdingFrom) { _correcting = false; _holdingFrom = 0; }
            if (_correcting)
            {
                double weight = Math.Exp(-Math.Max(0, ms - _correction.TimeMs) / 50);
                if (weight < 0.001) _correcting = false;
                else
                {
                    pose.X += _correction.X * weight;
                    pose.Y += _correction.Y * weight;
                    pose.Z += _correction.Z * weight;
                }
            }
            if (_rotCount > 0)
            {
                RotationAt(ms, ref pose);
                if (_rotCorrecting)
                {
                    double weight = Math.Exp(-Math.Max(0, ms - _rotCorrection.TimeMs) / 50);
                    if (weight < 0.001) _rotCorrecting = false;
                    else
                    {
                        var delta = new MovementSample { QW = 1 };
                        Mix(ref delta, _rotCorrection.QX, _rotCorrection.QY, _rotCorrection.QZ, _rotCorrection.QW, weight);
                        Compose(ref pose, delta, pose, false);
                    }
                }
            }
            _last = pose;
            _rendered = _count != 0;
            _rotRendered = _rotCount != 0;
            return true;
        }
    }
}
