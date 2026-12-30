package golemclient

import "math"

// PlaybackClock drives one shared presentation timeline. The zero value starts
// at 70 ms. Set IntervalMs to the expected reporting period (default 50 ms).
type PlaybackClock struct {
	IntervalMs                           float64
	delay, lastSample, lastNow, playback float64
	observed, started                    bool
}

// Reset forgets timing observations while retaining the configured interval.
func (c *PlaybackClock) Reset() { *c = PlaybackClock{IntervalMs: c.IntervalMs} }

// DelayMs returns the current target presentation delay in milliseconds.
func (c *PlaybackClock) DelayMs() float64 {
	if c.delay == 0 {
		return 70
	}
	return c.delay
}

// Observe records a fresh sample and the estimated server time at receipt,
// both in milliseconds. Concurrent entities sharing a tick count once.
func (c *PlaybackClock) Observe(sampleMs, serverMs float64) {
	if !finiteMovement(sampleMs) || !finiteMovement(serverMs) || c.observed && sampleMs <= c.lastSample {
		return
	}
	interval := c.IntervalMs
	if !(interval > 0) || !finiteMovement(interval) {
		interval = 50
	}
	gap := sampleMs - c.lastSample
	// Long idle gaps do not imply sustained packet loss.
	if c.observed && gap <= 3*interval+1 {
		interval = max(interval, gap)
	}
	c.observed = true
	c.lastSample = sampleMs
	c.delay = min(120, max(c.DelayMs(), interval+10+max(0, serverMs-sampleMs)))
}

// Advance returns nondecreasing playback time. Build headroom by holding
// briefly, then shed excess delay at 10 ms per second.
func (c *PlaybackClock) Advance(serverMs float64) float64 {
	if !finiteMovement(serverMs) {
		return c.playback
	}
	if !c.started {
		c.started = true
		c.playback = serverMs - c.DelayMs()
	} else {
		if serverMs <= c.lastNow {
			return c.playback
		}
		c.delay = max(70, c.DelayMs()-(serverMs-c.lastNow)*0.01)
		c.playback = max(c.playback, serverMs-c.delay)
	}
	c.lastNow = serverMs
	return c.playback
}

func finiteMovement(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// MovementSample is a pose in server milliseconds. Velocity is in world units
// per second. A zero quaternion denotes identity. Use Z=0 for planar motion.
type MovementSample struct {
	TimeMs         float64
	X, Y, Z        float64
	VX, VY, VZ     float64
	QX, QY, QZ, QW float64
	HasVelocity    bool
}

// MovementInterpolator retains 16 ordered samples. Its zero value is ready.
// Use one per visible entity and call Reset on discontinuities.
type MovementInterpolator struct {
	ring                 [16]MovementSample
	first, count         int
	last, correction     MovementSample
	rendered, correcting bool
}

// Reset drops history and prediction error.
func (m *MovementInterpolator) Reset() { *m = MovementInterpolator{} }

func (m *MovementInterpolator) at(i int) *MovementSample { return &m.ring[(m.first+i)&15] }

func normalizeMovement(q *MovementSample) {
	n := math.Sqrt(q.QX*q.QX + q.QY*q.QY + q.QZ*q.QZ + q.QW*q.QW)
	if n < 1e-12 || !finiteMovement(n) {
		q.QX, q.QY, q.QZ, q.QW = 0, 0, 0, 1
		return
	}
	q.QX /= n
	q.QY /= n
	q.QZ /= n
	q.QW /= n
}

func mixMovement(q *MovementSample, b MovementSample, t float64) {
	u := 1 - t
	if q.QX*b.QX+q.QY*b.QY+q.QZ*b.QZ+q.QW*b.QW < 0 {
		t = -t
	}
	q.QX = u*q.QX + t*b.QX
	q.QY = u*q.QY + t*b.QY
	q.QZ = u*q.QZ + t*b.QZ
	q.QW = u*q.QW + t*b.QW
	normalizeMovement(q)
}

// Push copies the newest authoritative sample. Same-time writes replace the
// endpoint. Older samples and nonfinite positions or velocities are rejected.
func (m *MovementInterpolator) Push(s MovementSample) bool {
	if !finiteMovement(s.TimeMs) || !finiteMovement(s.X) || !finiteMovement(s.Y) || !finiteMovement(s.Z) ||
		s.HasVelocity && (!finiteMovement(s.VX) || !finiteMovement(s.VY) || !finiteMovement(s.VZ)) {
		return false
	}
	latest := m.at(m.count - 1).TimeMs
	if m.count > 0 && s.TimeMs < latest {
		return false
	}
	prediction := m.rendered && m.last.TimeMs > latest
	if m.count == 0 || s.TimeMs > latest {
		if m.count == 16 {
			m.first = (m.first + 1) & 15
		} else {
			m.count++
		}
	}
	normalizeMovement(&s)
	*m.at(m.count - 1) = s
	if prediction {
		actual := m.evaluate(m.last.TimeMs)
		m.correction = m.last
		m.correction.X -= actual.X
		m.correction.Y -= actual.Y
		m.correction.Z -= actual.Z
		m.correcting = true
	}
	return true
}

func (m *MovementInterpolator) endpoint(i int) MovementSample {
	s := *m.at(i)
	if !s.HasVelocity {
		a, b := m.at(max(i-1, 0)), m.at(min(i+1, m.count-1))
		scale := 0.0
		if b.TimeMs > a.TimeMs {
			scale = 1000 / (b.TimeMs - a.TimeMs)
		}
		s.VX = (b.X - a.X) * scale
		s.VY = (b.Y - a.Y) * scale
		s.VZ = (b.Z - a.Z) * scale
	}
	return s
}

// Limit each tangent to avoid overshooting an endpoint on stops and reversals.
func movementHermite(a, b, va, vb, span, t float64) float64 {
	d := b - a
	if d == 0 {
		return a
	}
	ca := min(3, max(0, va*span/d))
	cb := min(3, max(0, vb*span/d))
	return a + d*t*(ca+t*(3-2*ca-cb+t*(ca+cb-2)))
}

func (m *MovementInterpolator) evaluate(ms float64) MovementSample {
	i := m.count - 1
	for i > 0 && m.at(i).TimeMs > ms {
		i--
	}
	a := m.endpoint(i)
	if ms > a.TimeMs {
		if i == m.count-1 {
			dt := min(50, ms-a.TimeMs) / 1000
			a.X += dt * a.VX
			a.Y += dt * a.VY
			a.Z += dt * a.VZ
		} else {
			b := m.endpoint(i + 1)
			span := (b.TimeMs - a.TimeMs) / 1000
			t := (ms - a.TimeMs) / (b.TimeMs - a.TimeMs)
			a.X = movementHermite(a.X, b.X, a.VX, b.VX, span, t)
			a.Y = movementHermite(a.Y, b.Y, a.VY, b.VY, span, t)
			a.Z = movementHermite(a.Z, b.Z, a.VZ, b.VZ, span, t)
			mixMovement(&a, b, t)
		}
	}
	a.TimeMs = ms
	a.HasVelocity = false
	a.VX, a.VY, a.VZ = 0, 0, 0
	return a
}

// Sample evaluates a render pose without allocating. The result contains
// position and rotation, with no authoritative velocity.
func (m *MovementInterpolator) Sample(ms float64) (MovementSample, bool) {
	if m.count == 0 || !finiteMovement(ms) {
		return MovementSample{}, false
	}
	out := m.evaluate(ms)
	if m.correcting {
		c := m.correction
		weight := math.Exp(-max(0, ms-c.TimeMs) / 50)
		if weight < 0.001 {
			m.correcting = false
		} else {
			out.X += c.X * weight
			out.Y += c.Y * weight
			out.Z += c.Z * weight
			mixMovement(&out, c, weight)
		}
	}
	m.last = out
	m.rendered = true
	return out, true
}
