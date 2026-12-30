/** Shared render timeline. All times are milliseconds in the estimated server clock. */
export class PlaybackClock {
  private delay = 70;
  private lastSample = -Infinity;
  private lastNow = -Infinity;
  private playback = 0;

  constructor(public intervalMs = 50) {}

  get delayMs(): number { return this.delay; }

  reset(): void {
    this.delay = 70;
    this.lastSample = this.lastNow = -Infinity;
    this.playback = 0;
  }

  /** Observe each distinct movement tick once. Ignore long quiet periods. */
  observe(sampleMs: number, serverMs: number): void {
    if (!Number.isFinite(sampleMs) || !Number.isFinite(serverMs) || sampleMs <= this.lastSample) return;
    let interval = this.intervalMs > 0 && Number.isFinite(this.intervalMs) ? this.intervalMs : 50;
    const gap = sampleMs - this.lastSample;
    if (gap <= 3 * interval + 1) interval = Math.max(interval, gap);
    this.lastSample = sampleMs;
    this.delay = Math.min(120, Math.max(this.delay, interval + 10 + Math.max(0, serverMs - sampleMs)));
  }

  /** Hold briefly when delay increases. Release headroom at 10 ms per second. */
  advance(serverMs: number): number {
    if (!Number.isFinite(serverMs) || serverMs <= this.lastNow) return this.playback;
    if (this.lastNow === -Infinity) this.playback = serverMs - this.delay;
    else {
      this.delay = Math.max(70, this.delay - (serverMs - this.lastNow) * 0.01);
      this.playback = Math.max(this.playback, serverMs - this.delay);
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

  /** Copy an authoritative sample. Same-time writes replace the endpoint. */
  push(s: MovementSample): boolean {
    if (!Number.isFinite(s.timeMs) || !Number.isFinite(s.x) || !Number.isFinite(s.y) || !Number.isFinite(s.z) ||
        (s.hasVelocity && (!Number.isFinite(s.vx) || !Number.isFinite(s.vy) || !Number.isFinite(s.vz)))) return false;
    const latest = this.at(this.count - 1).timeMs;
    if (this.count && s.timeMs < latest) return false;
    const predicted = this.rendered && this.last.timeMs > latest;
    if (!this.count || s.timeMs > latest) {
      if (this.count === 16) this.first = (this.first + 1) & 15;
      else this.count++;
    }
    const slot = this.at(this.count - 1);
    copy(slot, s);
    normalize(slot);
    if (predicted) {
      this.evaluate(this.last.timeMs, this.actual);
      const c = this.correction;
      copy(c, this.last);
      c.x -= this.actual.x; c.y -= this.actual.y; c.z -= this.actual.z;
      this.correcting = true;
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
        const dt = Math.min(50, ms - a.timeMs) / 1000;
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
        mix(out, c, weight);
      }
    }
    copy(this.last, out);
    this.rendered = true;
    return true;
  }
}
