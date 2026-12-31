/** Shared render timeline. All times are milliseconds in the estimated server clock. */
export class PlaybackClock {
  private delay = 70;
  private lastSample = -Infinity;
  private lastNow = -Infinity;
  private playback = 0;
  private lateSample = 0;
  private lateAt = 0;
  private lateDelay = 0;

  constructor(public intervalMs = 50) {}

  get delayMs(): number { return this.delay; }

  reset(): void {
    this.delay = 70;
    this.lastSample = this.lastNow = -Infinity;
    this.playback = this.lateDelay = 0;
  }

  /** Observe fresh deltas only. Use apply to exclude baselines and same-entity repairs. */
  observe(sampleMs: number, serverMs: number): void {
    if (!Number.isFinite(sampleMs) || !Number.isFinite(serverMs)) return;
    let interval = this.interval();
    if (serverMs - sampleMs > Math.max(120, 3 * interval + 10)) return;
    const gap = sampleMs - this.lastSample;
    if (gap <= 3 * interval + 1) interval = Math.max(interval, gap);
    if (gap > 0) this.lastSample = sampleMs;
    // Two distinct late reports, separated in arrival time. One burst counts once.
    const want = Math.min(120, interval + 10 + Math.max(0, serverMs - sampleMs));
    if (want <= 70) return;
    const elapsed = serverMs - this.lateAt;
    if (this.lateDelay && elapsed <= Math.max(100, 3 * this.interval() + 1)) {
      if (sampleMs === this.lateSample || elapsed < this.interval() / 2) return;
      this.delay = Math.max(this.delay, Math.min(want, this.lateDelay));
    }
    this.lateSample = sampleMs;
    this.lateAt = serverMs;
    this.lateDelay = want;
  }

  private interval(): number {
    return this.intervalMs > 0 && Number.isFinite(this.intervalMs) ? this.intervalMs : 50;
  }

  /** Apply one callback. A zero time seeds an untimed pose. Timed baselines continue history. */
  apply(history: MovementInterpolator, s: MovementSample, baseline: boolean, serverMs: number): boolean {
    return history.applyUpdate(s, baseline, serverMs, this, this.interval());
  }

  /** Slow playback by at most 10% to build headroom. Release headroom at 10 ms per second. */
  advance(serverMs: number): number {
    if (!Number.isFinite(serverMs) || serverMs <= this.lastNow) return this.playback;
    if (this.lastNow === -Infinity) this.playback = serverMs - this.delay;
    else {
      this.delay = Math.max(70, this.delay - (serverMs - this.lastNow) * 0.01);
      this.playback = Math.max(this.playback + (serverMs - this.lastNow) * 0.9, serverMs - this.delay);
    }
    this.lastNow = serverMs;
    return this.playback;
  }
}

/** Server milliseconds, world units per second and an XYZW quaternion. */
export class MovementSample {
  timeMs = 0;
  x = 0; y = 0; z = 0;
  vx = 0; vy = 0; vz = 0;
  qx = 0; qy = 0; qz = 0; qw = 1;
  hasVelocity = false;
}

function copy(a: MovementSample, b: MovementSample): void {
  a.timeMs = b.timeMs;
  a.x = b.x; a.y = b.y; a.z = b.z;
  a.vx = b.vx; a.vy = b.vy; a.vz = b.vz;
  a.qx = b.qx; a.qy = b.qy; a.qz = b.qz; a.qw = b.qw;
  a.hasVelocity = b.hasVelocity;
}

function normalize(q: MovementSample): void {
  const n = Math.sqrt(q.qx*q.qx + q.qy*q.qy + q.qz*q.qz + q.qw*q.qw);
  if (!Number.isFinite(n) || n < 1e-12) {
    q.qx = q.qy = q.qz = 0;
    q.qw = 1;
    return;
  }
  q.qx /= n; q.qy /= n; q.qz /= n; q.qw /= n;
}

function mix(q: MovementSample, b: MovementSample, t: number): void {
  const u = 1 - t;
  if (q.qx*b.qx + q.qy*b.qy + q.qz*b.qz + q.qw*b.qw < 0) t = -t;
  q.qx = u*q.qx + t*b.qx; q.qy = u*q.qy + t*b.qy;
  q.qz = u*q.qz + t*b.qz; q.qw = u*q.qw + t*b.qw;
  normalize(q);
}

// Read both inputs before writing so out may alias a or b.
function compose(out: MovementSample, a: MovementSample, b: MovementSample, inverse: boolean): void {
  const x = inverse ? -b.qx : b.qx, y = inverse ? -b.qy : b.qy, z = inverse ? -b.qz : b.qz;
  const qx = a.qw*x + a.qx*b.qw + a.qy*z - a.qz*y;
  const qy = a.qw*y - a.qx*z + a.qy*b.qw + a.qz*x;
  const qz = a.qw*z + a.qx*y - a.qy*x + a.qz*b.qw;
  out.qw = a.qw*b.qw - a.qx*x - a.qy*y - a.qz*z;
  out.qx = qx; out.qy = qy; out.qz = qz;
}

// Limit tangents at stops and reversals.
function hermite(a: number, b: number, va: number, vb: number, span: number, t: number): number {
  const d = b - a;
  if (d === 0) return a;
  const ca = Math.min(3, Math.max(0, va * span / d));
  const cb = Math.min(3, Math.max(0, vb * span / d));
  return a + d * t * (ca + t * (3 - 2*ca - cb + t * (ca + cb - 2)));
}

/** Per-entity 16-sample history. Reuse an output object for each presentation. */
export class MovementInterpolator {
  private readonly ring = Array.from({length: 16}, () => new MovementSample());
  private readonly last = new MovementSample();
  private readonly correction = new MovementSample();
  private readonly actual = new MovementSample();
  private readonly right = new MovementSample();
  private first = 0;
  private count = 0;
  private rendered = false;
  private correcting = false;

  reset(): void {
    this.first = this.count = 0;
    this.rendered = this.correcting = false;
  }

  private at(i: number): MovementSample { return this.ring[(this.first + i) & 15]; }

  private valid(s: MovementSample): boolean {
    return Number.isFinite(s.timeMs) && Number.isFinite(s.x) && Number.isFinite(s.y) && Number.isFinite(s.z) &&
      (!s.hasVelocity || (Number.isFinite(s.vx) && Number.isFinite(s.vy) && Number.isFinite(s.vz)));
  }

  /** @internal Used by PlaybackClock.apply. */
  applyUpdate(s: MovementSample, baseline: boolean, serverMs: number, clock: PlaybackClock, interval: number): boolean {
    if (!this.valid(s) || s.timeMs < 0) return false;
    if (s.timeMs === 0) {
      this.seed(s, 0, true);
      return true;
    }
    const prev = this.count ? this.at(this.count - 1) : undefined;
    const fresh = !prev || s.timeMs > prev.timeMs;
    // Keep the rendered frame for correction if the first timed step is late.
    if (prev?.timeMs === 0) prev.timeMs = s.timeMs - interval;
    else if (prev && s.timeMs - prev.timeMs > Math.max(170, 3 * interval + 1) && this.idleRestart(s, interval))
      this.seed(prev, s.timeMs - interval, false);
    if (!this.insert(s)) return false;
    if (fresh && !baseline) clock.observe(s.timeMs, serverMs);
    return true;
  }

  private seed(s: MovementSample, time: number, reset: boolean): void {
    if (reset) this.reset();
    const slot = this.actual;
    copy(slot, s);
    slot.timeMs = time;
    slot.hasVelocity = true;
    slot.vx = slot.vy = slot.vz = 0;
    this.insert(slot);
  }

  // Keep the full span if the displacement exceeds two known steps.
  private idleRestart(s: MovementSample, interval: number): boolean {
    const p = this.actual;
    this.endpoint(this.count - 1, p);
    let speed2 = p.vx*p.vx + p.vy*p.vy + p.vz*p.vz;
    if (s.hasVelocity) speed2 = Math.max(speed2, s.vx*s.vx + s.vy*s.vy + s.vz*s.vz);
    const dx = s.x - p.x, dy = s.y - p.y, dz = s.z - p.z, span = 2 * interval / 1000;
    return speed2 === 0 || dx*dx + dy*dy + dz*dz <= speed2 * span * span;
  }

  /** Copy an authoritative sample. Same-time writes replace the endpoint. */
  push(s: MovementSample): boolean {
    return this.valid(s) && this.insert(s);
  }

  private insert(s: MovementSample): boolean {
    const latest = this.count ? this.at(this.count - 1).timeMs : -Infinity;
    if (s.timeMs < latest) return false;
    if (s.timeMs > latest) {
      if (this.count === 16) this.first = (this.first + 1) & 15;
      else this.count++;
    }
    const slot = this.at(this.count - 1);
    copy(slot, s);
    normalize(slot);
    // Derived tangents and same-time replacements can also revise the rendered segment.
    if (this.rendered && (this.last.timeMs > this.at(Math.max(0, this.count - 3)).timeMs || this.count === 1)) {
      this.evaluate(this.last.timeMs, this.actual);
      const c = this.correction;
      copy(c, this.last);
      c.x -= this.actual.x; c.y -= this.actual.y; c.z -= this.actual.z;
      compose(c, this.last, this.actual, true);
      this.correcting = c.x !== 0 || c.y !== 0 || c.z !== 0 || Math.abs(c.qw) < 1 - 1e-14;
    }
    return true;
  }

  private endpoint(i: number, s: MovementSample): void {
    copy(s, this.at(i));
    if (s.hasVelocity) return;
    const a = this.at(Math.max(0, i - 1));
    const b = this.at(Math.min(i + 1, this.count - 1));
    const scale = b.timeMs > a.timeMs ? 1000 / (b.timeMs - a.timeMs) : 0;
    s.vx = (b.x - a.x) * scale; s.vy = (b.y - a.y) * scale; s.vz = (b.z - a.z) * scale;
  }

  private evaluate(ms: number, a: MovementSample): void {
    let i = this.count - 1;
    while (i > 0 && this.at(i).timeMs > ms) i--;
    this.endpoint(i, a);
    if (ms > a.timeMs) {
      if (i === this.count - 1) {
        const age = ms - a.timeMs;
        const dt = age > 50 ? 0.05 * Math.exp((50 - age) / 50) : age / 1000;
        a.x += dt * a.vx; a.y += dt * a.vy; a.z += dt * a.vz;
      } else {
        const b = this.right;
        this.endpoint(i + 1, b);
        const span = (b.timeMs - a.timeMs) / 1000;
        const t = (ms - a.timeMs) / (b.timeMs - a.timeMs);
        a.x = hermite(a.x, b.x, a.vx, b.vx, span, t);
        a.y = hermite(a.y, b.y, a.vy, b.vy, span, t);
        a.z = hermite(a.z, b.z, a.vz, b.vz, span, t);
        mix(a, b, t);
      }
    }
    a.timeMs = ms;
    a.hasVelocity = false;
    a.vx = a.vy = a.vz = 0;
  }

  /** Write position and rotation into out. Return false until a sample arrives. */
  sample(ms: number, out: MovementSample): boolean {
    if (!this.count || !Number.isFinite(ms)) return false;
    this.evaluate(ms, out);
    if (this.correcting) {
      const c = this.correction;
      const weight = Math.exp(-Math.max(0, ms - c.timeMs) / 50);
      if (weight < 0.001) this.correcting = false;
      else {
        out.x += c.x * weight; out.y += c.y * weight; out.z += c.z * weight;
        const delta = this.actual;
        delta.qx = delta.qy = delta.qz = 0;
        delta.qw = 1;
        mix(delta, c, weight);
        compose(out, delta, out, false);
      }
    }
    copy(this.last, out);
    this.rendered = true;
    return true;
  }
}
