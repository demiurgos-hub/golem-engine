package golemclient

import "math"

// PlaybackClock drives one shared presentation timeline. The zero value starts
// at 70 ms. Set IntervalMs to the expected reporting period (default 50 ms).
type PlaybackClock struct {
	IntervalMs                           float64
	delay, lastSample, lastNow, playback float64
	lateSample, lateAt, lateDelay        float64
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

// Observe records a fresh delta in server milliseconds. Exclude baselines and
// same-entity repairs. Apply handles these checks for generated callbacks.
func (c *PlaybackClock) Observe(sampleMs, serverMs float64) {
	if !finiteMovement(sampleMs) || !finiteMovement(serverMs) {
		return
	}
	interval := c.interval()
	if serverMs-sampleMs > max(120, 3*interval+10) {
		return // stale replay
	}
	gap := sampleMs - c.lastSample
	// Long idle gaps do not imply sustained packet loss.
	if c.observed && gap <= 3*interval+1 {
		interval = max(interval, gap)
	}
	if gap > 0 || !c.observed {
		c.lastSample = sampleMs
	}
	c.observed = true
	// Require two distinct late reports, separated in arrival time so a single
	// packet (or burst of queued callbacks) cannot slow the whole group.
	want := min(120, interval+10+max(0, serverMs-sampleMs))
	if want <= 70 {
		return
	}
	elapsed := serverMs - c.lateAt
	if c.lateDelay != 0 && elapsed <= max(100, 3*c.interval()+1) {
		if sampleMs == c.lateSample || elapsed < c.interval()/2 {
			return
		}
		c.delay = max(c.DelayMs(), min(want, c.lateDelay))
	}
	c.lateSample, c.lateAt, c.lateDelay = sampleMs, serverMs, want
}

func (c *PlaybackClock) interval() float64 {
	if c.IntervalMs > 0 && finiteMovement(c.IntervalMs) {
		return c.IntervalMs
	}
	return 50
}

// Apply processes a movement callback for one entity. Use TimeMs zero for an
// untimed pose. Timed baselines continue history without affecting delay.
func (c *PlaybackClock) Apply(m *MovementInterpolator, s MovementSample, baseline bool, serverMs float64) bool {
	if !validMovement(s) || s.TimeMs < 0 {
		return false
	}
	if s.TimeMs == 0 {
		m.seed(s, 0, true)
		return true
	}
	fresh := true
	if m.count > 0 {
		prev := m.at(m.count - 1)
		fresh = s.TimeMs > prev.TimeMs
		interval := c.interval()
		if prev.TimeMs == 0 {
			// Retime the stationary pose in place so a late first step can
			// still correct against the last rendered frame.
			prev.TimeMs = s.TimeMs - interval
		} else if s.TimeMs-prev.TimeMs > max(170, 3*interval+1) && m.idleRestart(s, interval) {
			m.seed(*prev, s.TimeMs-interval, false)
		}
	}
	if !m.insert(s) {
		return false
	}
	if fresh && !baseline {
		c.Observe(s.TimeMs, serverMs)
	}
	return true
}

func (m *MovementInterpolator) seed(s MovementSample, ms float64, reset bool) {
	if reset {
		m.Reset()
	}
	s.TimeMs, s.HasVelocity = ms, true
	s.VX, s.VY, s.VZ = 0, 0, 0
	m.insert(s)
}

// Beyond the buffer plus extrapolation, distinguish a small step from travel
// across a loss gap. Never compress several known steps into a single report.
func (m *MovementInterpolator) idleRestart(s MovementSample, interval float64) bool {
	p := m.endpoint(m.count - 1)
	speed2 := p.VX*p.VX + p.VY*p.VY + p.VZ*p.VZ
	if s.HasVelocity {
		speed2 = max(speed2, s.VX*s.VX+s.VY*s.VY+s.VZ*s.VZ)
	}
	dx, dy, dz := s.X-p.X, s.Y-p.Y, s.Z-p.Z
	span := 2 * interval / 1000
	return speed2 == 0 || dx*dx+dy*dy+dz*dz <= speed2*span*span
}

// Advance grows headroom by slowing playback at most 10% and sheds
// excess delay at 10 ms per second.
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
		c.playback = max(c.playback+(serverMs-c.lastNow)*0.9, serverMs-c.delay)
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

// composeMovement multiplies two unit rotations, optionally inverting b.
func composeMovement(out *MovementSample, a, b MovementSample, inverse bool) {
	if inverse {
		b.QX, b.QY, b.QZ = -b.QX, -b.QY, -b.QZ
	}
	out.QX = a.QW*b.QX + a.QX*b.QW + a.QY*b.QZ - a.QZ*b.QY
	out.QY = a.QW*b.QY - a.QX*b.QZ + a.QY*b.QW + a.QZ*b.QX
	out.QZ = a.QW*b.QZ + a.QX*b.QY - a.QY*b.QX + a.QZ*b.QW
	out.QW = a.QW*b.QW - a.QX*b.QX - a.QY*b.QY - a.QZ*b.QZ
}

func validMovement(s MovementSample) bool {
	return finiteMovement(s.TimeMs) && finiteMovement(s.X) && finiteMovement(s.Y) && finiteMovement(s.Z) &&
		(!s.HasVelocity || (finiteMovement(s.VX) && finiteMovement(s.VY) && finiteMovement(s.VZ)))
}

// Push copies the newest authoritative sample. Same-time writes replace the
// endpoint. Older samples and nonfinite positions or velocities are rejected.
func (m *MovementInterpolator) Push(s MovementSample) bool {
	return validMovement(s) && m.insert(s)
}

func (m *MovementInterpolator) insert(s MovementSample) bool {
	replace := false
	if m.count > 0 {
		latest := m.at(m.count - 1).TimeMs
		if s.TimeMs < latest {
			return false
		}
		replace = s.TimeMs == latest
	}
	if !replace {
		if m.count == 16 {
			m.first = (m.first + 1) & 15
		} else {
			m.count++
		}
	}
	normalizeMovement(&s)
	*m.at(m.count - 1) = s
	// A replacement or a newly derived tangent can change the last rendered segment.
	if m.rendered && (m.last.TimeMs > m.at(max(0, m.count-3)).TimeMs || m.count == 1) {
		actual := m.evaluate(m.last.TimeMs)
		m.correction = m.last
		m.correction.X -= actual.X
		m.correction.Y -= actual.Y
		m.correction.Z -= actual.Z
		composeMovement(&m.correction, m.last, actual, true)
		c := &m.correction
		m.correcting = c.X != 0 || c.Y != 0 || c.Z != 0 || math.Abs(c.QW) < 1-1e-14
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
			age := ms - a.TimeMs
			dt := age / 1000
			if age > 50 {
				dt = 0.05 * math.Exp((50-age)/50)
			}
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
			delta := MovementSample{QW: 1}
			mixMovement(&delta, c, weight)
			composeMovement(&out, delta, out, false)
		}
	}
	m.last = out
	m.rendered = true
	return out, true
}
