using System;
using System.Diagnostics;

namespace GolemEngine.Unity
{
    /// <summary>Smoothed estimate of server ticks on a local monotonic millisecond clock.</summary>
    public sealed class ServerTickClock
    {
        private struct Point { internal double At, Offset; }
        private Point[] _window;
        private int _head, _count;
        private double _server, _at, _arrival;

        public static double NowMs => Stopwatch.GetTimestamp() * (1000.0 / Stopwatch.Frequency);
        public ulong Tick { get; private set; }
        public int TickRate { get; private set; }
        public bool Stale(double now) => TickRate == 0 || now - _arrival >= 2000;

        public void Reset()
        {
            Tick = 0;
            TickRate = _head = _count = 0;
            _arrival = _server = _at = 0;
        }

        public void Observe(ulong tick, int rate, double now)
        {
            if (rate <= 0 || double.IsNaN(now) || double.IsInfinity(now)) return;
            if (rate != TickRate) Reset();
            var ms = tick * 1000.0 / rate;
            var offset = ms - now;
            // Monotone deque, retaining the least delayed observation for two seconds.
            _window ??= new Point[128];
            if (Stale(now) || now < _at - 250)
            {
                _head = 0;
                _count = 1;
                _window[0] = new Point { At = now, Offset = offset };
                _server = ms;
                _at = _arrival = now;
                Tick = tick;
                TickRate = rate;
                return;
            }
            while (_count > 0 && _window[(_head + _count - 1) % _window.Length].Offset <= offset) _count--;
            if (_count == _window.Length)
            {
                var larger = new Point[_count * 2];
                for (int i = 0; i < _count; i++) larger[i] = _window[(_head + i) % _count];
                _window = larger;
                _head = 0;
            }
            _window[(_head + _count++) % _window.Length] = new Point { At = now, Offset = offset };
            _arrival = now;
            Tick = Math.Max(Tick, tick);
            TickRate = rate;
            Advance(now);
            _server = Math.Max(_server, (Tick - 1.0) * 1000 / rate);
        }

        public double? Estimate(double now)
        {
            if (TickRate == 0) return null;
            Advance(now);
            return _server * TickRate / 1000;
        }

        public double? TickTime(ulong tick) => TickRate == 0 ? (double?)null : _at + tick * 1000.0 / TickRate - _server;

        private void Advance(double now)
        {
            double dt = now - _at;
            if (!(dt >= 0)) return;
            while (_count > 1 && _window[_head].At < now - 2000)
            {
                _head = (_head + 1) % _window.Length;
                _count--;
            }
            double predicted = _server + dt;
            double error = now + _window[_head].Offset - predicted;
            double next = predicted + (error > 1000 ? error : error * (1 - Math.Exp(-dt / 250)));
            _server = Math.Max(_server, Math.Min(next, Tick * 1000.0 / TickRate + 2000));
            _at = now;
        }
    }
}
