package golemclient

import "math"

// PlaybackClock drives one shared presentation timeline. The zero value starts
// at 70 ms. Set IntervalMs to the expected reporting period (default 50 ms).
type PlaybackClock struct {
	IntervalMs               float64
	delay, lastNow, playback float64
	started                  bool
	position, rotation       cadence
}

type cadence struct {
	lastSample, lateSample, lateAt, lateDelay float64
	observed                                  bool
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
// same-entity repairs. ApplyFrame handles these checks for generated callbacks.
func (c *PlaybackClock) Observe(sampleMs, serverMs float64) {
	c.observe(&c.position, sampleMs, serverMs)
}

func (c *PlaybackClock) observe(track *cadence, sampleMs, serverMs float64) {
	if !finiteMovement(sampleMs) || !finiteMovement(serverMs) {
		return
	}
	interval := c.interval()
	if serverMs-sampleMs > max(120, 3*interval+10) {
		return // stale replay
	}
	gap := sampleMs - track.lastSample
	// Long idle gaps do not imply sustained packet loss.
	if track.observed && gap <= 3*interval+1 {
		interval = max(interval, gap)
	}
	if gap > 0 || !track.observed {
		track.lastSample = sampleMs
	}
	track.observed = true
	// Require two distinct late reports, separated in arrival time so a single
	// packet (or burst of queued callbacks) cannot slow the whole group.
	want := min(120, interval+10+max(0, serverMs-sampleMs))
	if want <= 70 {
		return
	}
	elapsed := serverMs - track.lateAt
	if track.lateDelay != 0 && elapsed <= max(100, 3*c.interval()+1) {
		if sampleMs == track.lateSample || elapsed < c.interval()/2 {
			return
		}
		c.delay = max(c.DelayMs(), min(want, track.lateDelay))
	}
	track.lateSample, track.lateAt, track.lateDelay = sampleMs, serverMs, want
}

func (c *PlaybackClock) interval() float64 {
	if c.IntervalMs > 0 && finiteMovement(c.IntervalMs) {
		return c.IntervalMs
	}
	return 50
}

// MovementFrame contains a generated pose and the authoritative ticks for its
// selected components. A zero sample time on a full state is a discontinuity.
type MovementFrame struct {
	SampleTick, BatchTick, ChangedMask   uint64
	PositionTick, RotationTick, StopTick uint64
	StopX, StopY, StopZ                  float64
	Baseline, HasPosition, HasRotation   bool
	Pose                                 MovementSample
}

// Select resolves optional lag once, before the generated movement callback.
func (f *MovementFrame) Select(position, rotation, lag uint64) {
	f.HasPosition = f.ChangedMask == 0 || f.ChangedMask&position != 0
	f.HasRotation = rotation != 0 && (f.ChangedMask == 0 || f.ChangedMask&rotation != 0)
	f.PositionTick, f.RotationTick = f.SampleTick, f.SampleTick
	if age := lag >> 1; age <= f.SampleTick {
		if lag&1 != 0 {
			f.RotationTick -= age
		} else {
			f.PositionTick -= age
		}
	}
}

// Yaw sets rotation around the positive Y axis in degrees.
func (f *MovementFrame) Yaw(y float64) {
	f.Pose.QX, f.Pose.QZ = 0, 0
	f.Pose.QY, f.Pose.QW = math.Sincos(y * math.Pi / 360)
}

// Euler composes degrees in Unity's extrinsic Z, X, Y order.
func (f *MovementFrame) Euler(x, y, z float64) {
	sx, cx := math.Sincos(x * math.Pi / 360)
	sy, cy := math.Sincos(y * math.Pi / 360)
	sz, cz := math.Sincos(z * math.Pi / 360)
	f.Quaternion(cy*sx*cz+sy*cx*sz, sy*cx*cz-cy*sx*sz, cy*cx*sz-sy*sx*cz, cy*cx*cz+sy*sx*sz)
}

// Quaternion sets an XYZW rotation. A zero quaternion represents identity.
func (f *MovementFrame) Quaternion(x, y, z, w float64) {
	f.Pose.QX, f.Pose.QY, f.Pose.QZ, f.Pose.QW = x, y, z, w
	normalizeMovement(&f.Pose)
}

// ApplyFrame updates selected tracks using the simulation tick rate and
// estimated server time in milliseconds. Advance once per render frame.
func (c *PlaybackClock) ApplyFrame(m *MovementInterpolator, f MovementFrame, tickRate, serverMs float64) bool {
	if tickRate <= 0 || !finiteMovement(tickRate) || !validMovement(f.Pose) {
		return false
	}
	scale := 1000 / tickRate
	if f.SampleTick == 0 && f.ChangedMask == 0 {
		m.Reset()
	}
	ok := !f.HasPosition && !f.HasRotation
	s := f.Pose
	if f.HasPosition {
		if f.StopTick > 0 && f.StopTick < f.PositionTick && m.count > 0 && float64(f.StopTick)*scale >= m.at(m.count-1).TimeMs {
			c.applyPosition(m, MovementSample{TimeMs: float64(f.StopTick) * scale, X: f.StopX, Y: f.StopY, Z: f.StopZ, HasVelocity: true}, true, serverMs, true)
		}
		s.TimeMs = float64(f.PositionTick) * scale
		if s.TimeMs != 0 || m.count == 0 || f.SampleTick == 0 {
			ok = c.applyPosition(m, s, f.Baseline, serverMs, f.StopTick != 0 && f.PositionTick == f.StopTick)
		}
	}
	if f.HasRotation {
		if f.SampleTick == 0 {
			m.rotFirst, m.rotCount, m.rotCorrecting, m.rotRendered = 0, 0, false, false
		}
		s.TimeMs = float64(f.RotationTick) * scale
		if s.TimeMs != 0 || m.rotCount == 0 || f.SampleTick == 0 {
			ok = m.turn(s, c, f.Baseline, serverMs) || ok
		}
	}
	return ok
}

func (c *PlaybackClock) applyPosition(m *MovementInterpolator, s MovementSample, baseline bool, serverMs float64, stop bool) bool {
	if !validMovement(s) || s.TimeMs < 0 {
		return false
	}
	if s.TimeMs == 0 {
		m.first, m.count, m.holdingFrom = 0, 0, 0
		m.correcting, m.rendered = false, false
		m.seed(s, 0)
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
		} else if gap := s.TimeMs - prev.TimeMs; gap > interval && (prev.stop || gap > max(170, 3*interval+1)) && m.idleRestart(s, interval, baseline) {
			m.seed(prev.sample(), s.TimeMs-interval)
		}
	}
	if !m.insert(s, stop) {
		return false
	}
	if fresh && !baseline {
		c.Observe(s.TimeMs, serverMs)
	}
	return true
}

func (m *MovementInterpolator) seed(s MovementSample, ms float64) {
	s.TimeMs, s.HasVelocity = ms, true
	s.VX, s.VY, s.VZ = 0, 0, 0
	m.insert(s, false)
}

// A small physics adjustment can end a stop tick. Compare its speed with
// the last moving segment before it, without borrowing an older sprint.
func (m *MovementInterpolator) preStopSpeedSquared(interval float64) float64 {
	speed2 := 0.0
	for i := m.count - 1; i > 0; i-- {
		a, b := m.at(i-1), m.at(i)
		gap := b.TimeMs - a.TimeMs
		// Count the step leaving a stop, allowing 1 ms for rounding.
		// A longer gap can include time spent standing still.
		if a.stop && gap > interval+1 {
			break
		}
		x, y, z := b.X-a.X, b.Y-a.Y, b.Z-a.Z
		scale := 1000 / gap
		travel2 := x*x + y*y + z*z
		speed2 = max(speed2, travel2*scale*scale)
		if a.stop || (!b.stop && travel2 > 0) {
			break
		}
	}
	return speed2
}

func (m *MovementInterpolator) idleRestart(s MovementSample, interval float64, baseline bool) bool {
	p := m.endpoint(m.count - 1)
	speed2 := p.VX*p.VX + p.VY*p.VY + p.VZ*p.VZ
	if s.HasVelocity {
		speed2 = max(speed2, s.VX*s.VX+s.VY*s.VY+s.VZ*s.VZ)
	}
	dx, dy, dz := s.X-p.X, s.Y-p.Y, s.Z-p.Z
	span := 2 * interval / 1000
	if m.at(m.count - 1).stop {
		span = 1.25 * interval / 1000
		if speed2 == 0 {
			speed2 = m.preStopSpeedSquared(interval)
		}
	}
	// An isolated repair gives no evidence that the whole gap was idle.
	if speed2 == 0 {
		return !baseline
	}
	return dx*dx+dy*dy+dz*dz <= speed2*span*span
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

type positionKey struct {
	TimeMs, X, Y, Z, VX, VY, VZ float64
	HasVelocity, stop           bool
}

func (k positionKey) sample() MovementSample {
	return MovementSample{TimeMs: k.TimeMs, X: k.X, Y: k.Y, Z: k.Z, VX: k.VX, VY: k.VY, VZ: k.VZ, HasVelocity: k.HasVelocity, QW: 1}
}

type rotationKey struct{ time, x, y, z, w float64 }

func (k rotationKey) sample() MovementSample {
	return MovementSample{TimeMs: k.time, QX: k.x, QY: k.y, QZ: k.z, QW: k.w}
}

// MovementInterpolator retains 16 ordered keys per track. Its zero value is ready.
// Use one per visible entity and call Reset on discontinuities.
type MovementInterpolator struct {
	ring                       [16]positionKey
	rotations                  [16]rotationKey
	rotFirst, rotCount         int
	rotCorrection              MovementSample
	holdingFrom                float64
	rotCorrecting, rotRendered bool
	first, count               int
	last, correction           MovementSample
	rendered, correcting       bool
}

// Reset drops history and prediction error.
func (m *MovementInterpolator) Reset() { *m = MovementInterpolator{} }

func (m *MovementInterpolator) at(i int) *positionKey { return &m.ring[(m.first+i)&15] }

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
// endpoint. A sample older than either track or containing nonfinite position
// or velocity is rejected without changing either track.
func (m *MovementInterpolator) Push(s MovementSample) bool {
	return validMovement(s) && (m.rotCount == 0 || s.TimeMs >= m.rot(m.rotCount-1).time) &&
		m.insert(s, false) && m.turn(s, nil, true, 0)
}

func (m *MovementInterpolator) insert(s MovementSample, stop bool) bool {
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
	if replace && m.at(m.count-1).stop {
		stop = true
	}
	if stop {
		s.HasVelocity = true
		s.VX, s.VY, s.VZ = 0, 0, 0
	}
	key := positionKey{s.TimeMs, s.X, s.Y, s.Z, s.VX, s.VY, s.VZ, s.HasVelocity, stop}
	if replace && *m.at(m.count - 1) == key {
		return true
	}
	*m.at(m.count - 1) = key
	if stop {
		// Consume a late stop now. A restart in the same batch must blend
		// from the hold, without carrying forward any pre-stop prediction.
		if m.rendered && m.last.TimeMs >= s.TimeMs {
			m.last.X, m.last.Y, m.last.Z = s.X, s.Y, s.Z
			m.correcting = false
			return true
		}
		if m.holdingFrom == 0 || s.TimeMs < m.holdingFrom {
			m.holdingFrom = s.TimeMs
		}
	}
	// A replacement or a newly derived tangent can change the last rendered segment.
	if m.rendered && (m.last.TimeMs > m.at(max(0, m.count-3)).TimeMs || m.count == 1) {
		actual := m.evaluate(m.last.TimeMs)
		m.correction = m.last
		m.correction.X -= actual.X
		m.correction.Y -= actual.Y
		m.correction.Z -= actual.Z
		c := &m.correction
		// Ignore float32 tangent noise below one millionth of a world unit.
		m.correcting = math.Abs(c.X) > 1e-6 || math.Abs(c.Y) > 1e-6 || math.Abs(c.Z) > 1e-6
	}
	return true
}

func (m *MovementInterpolator) endpoint(i int) MovementSample {
	s := m.at(i).sample()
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
			if age > 50 && (a.VX != 0 || a.VY != 0 || a.VZ != 0) {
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
	if m.count == 0 && m.rotCount == 0 || !finiteMovement(ms) {
		return MovementSample{}, false
	}
	out := MovementSample{TimeMs: ms, QW: 1}
	if m.count > 0 {
		out = m.evaluate(ms)
	}
	if m.holdingFrom != 0 && ms >= m.holdingFrom {
		m.correcting = false
		m.holdingFrom = 0
	}
	if m.correcting {
		c := m.correction
		weight := math.Exp(-max(0, ms-c.TimeMs) / 50)
		if weight < 0.001 {
			m.correcting = false
		} else {
			out.X += c.X * weight
			out.Y += c.Y * weight
			out.Z += c.Z * weight
		}
	}
	if m.rotCount > 0 {
		q := m.rotationAt(ms)
		if m.rotCorrecting {
			weight := math.Exp(-max(0, ms-m.rotCorrection.TimeMs) / 50)
			if weight < 0.001 {
				m.rotCorrecting = false
			} else {
				delta := MovementSample{QW: 1}
				mixMovement(&delta, m.rotCorrection, weight)
				composeMovement(&q, delta, q, false)
			}
		}
		out.QX, out.QY, out.QZ, out.QW = q.QX, q.QY, q.QZ, q.QW
	}
	m.last = out
	m.rendered, m.rotRendered = m.count != 0, m.rotCount != 0
	return out, true
}

func (m *MovementInterpolator) rot(i int) *rotationKey { return &m.rotations[(m.rotFirst+i)&15] }

func (m *MovementInterpolator) advanceRotation() {
	if m.rotCount == 16 {
		m.rotFirst = (m.rotFirst + 1) & 15
	} else {
		m.rotCount++
	}
}

func (m *MovementInterpolator) turn(s MovementSample, clock *PlaybackClock, baseline bool, serverMs float64) bool {
	normalizeMovement(&s)
	k := rotationKey{s.TimeMs, s.QX, s.QY, s.QZ, s.QW}
	fresh := true
	if m.rotCount > 0 {
		prev := m.rot(m.rotCount - 1)
		if k.time < prev.time {
			return false
		}
		fresh = k.time > prev.time
		if !fresh && (k == *prev || (k.x == -prev.x && k.y == -prev.y && k.z == -prev.z && k.w == -prev.w)) {
			return true
		}
		if clock != nil && fresh {
			interval := clock.interval()
			if prev.time == 0 {
				prev.time = k.time - interval
			} else if k.time-prev.time > max(170, 3*interval+1) {
				// Preserve the completed turn. Only the new hold may be timed
				// relative to the restart, using the last regular rotation gap.
				if m.rotCount > 1 {
					gap := prev.time - m.rot(m.rotCount-2).time
					if gap <= 3*interval+1 {
						interval = max(interval, gap)
					}
				}
				hold := *prev
				hold.time = k.time - interval
				m.advanceRotation()
				*m.rot(m.rotCount - 1) = hold
			}
		}
	}
	if fresh {
		m.advanceRotation()
		if !baseline && clock != nil {
			clock.observe(&clock.rotation, k.time, serverMs)
		}
	}
	*m.rot(m.rotCount - 1) = k
	if m.rotRendered && (m.rotCount == 1 || m.last.TimeMs > m.rot(m.rotCount-2).time) {
		actual := m.rotationAt(m.last.TimeMs)
		m.rotCorrection.TimeMs = m.last.TimeMs
		composeMovement(&m.rotCorrection, m.last, actual, true)
		m.rotCorrecting = math.Abs(m.rotCorrection.QW) < 1-1e-14
	}
	return true
}

func (m *MovementInterpolator) rotationAt(ms float64) MovementSample {
	i := m.rotCount - 1
	for i > 0 && m.rot(i).time > ms {
		i--
	}
	a := m.rot(i).sample()
	if i+1 < m.rotCount && ms > a.TimeMs {
		b := m.rot(i + 1).sample()
		mixMovement(&a, b, (ms-a.TimeMs)/(b.TimeMs-a.TimeMs))
	}
	return a
}
