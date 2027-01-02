class Cadence {
  lastSample = -Infinity;
  lateSample = 0;
  lateAt = 0;
  lateDelay = 0;
}

/** Shared render timeline. All times are milliseconds in the estimated server clock. */
export class PlaybackClock {
  private delay = 70;
  private position = new Cadence();
  private rotation = new Cadence();
  private lastNow = -Infinity;
  private playback = 0;

  constructor(public intervalMs = 50) {}

  get delayMs(): number { return this.delay; }

  reset(): void {
    this.delay = 70;
    this.position.lastSample = this.rotation.lastSample = this.lastNow = -Infinity;
    this.playback = this.position.lateDelay = this.rotation.lateDelay = 0;
  }

  /** Observe fresh deltas only. Use applyFrame to exclude baselines and same-entity repairs. */
  observe(sampleMs: number, serverMs: number, rotation = false): void {
    const track = rotation ? this.rotation : this.position;
    if (!Number.isFinite(sampleMs) || !Number.isFinite(serverMs)) return;
    let interval = this.interval();
    if (serverMs - sampleMs > Math.max(120, 3 * interval + 10)) return;
    const gap = sampleMs - track.lastSample;
    if (gap <= 3 * interval + 1) interval = Math.max(interval, gap);
    if (gap > 0) track.lastSample = sampleMs;
    // Two distinct late reports, separated in arrival time. One burst counts once.
    const want = Math.min(120, interval + 10 + Math.max(0, serverMs - sampleMs));
    if (want <= 70) return;
    const elapsed = serverMs - track.lateAt;
    if (track.lateDelay && elapsed <= Math.max(100, 3 * this.interval() + 1)) {
      if (sampleMs === track.lateSample || elapsed < this.interval() / 2) return;
      this.delay = Math.max(this.delay, Math.min(want, track.lateDelay));
    }
    track.lateSample = sampleMs;
    track.lateAt = serverMs;
    track.lateDelay = want;
  }

  private interval(): number {
    return this.intervalMs > 0 && Number.isFinite(this.intervalMs) ? this.intervalMs : 50;
  }

  /** Apply a generated frame using the simulation tick rate and estimated server milliseconds. */
  applyFrame(history: MovementInterpolator, f: MovementFrame, tickRate: number, serverMs: number): boolean {
    return tickRate > 0 && Number.isFinite(tickRate) &&
      history.applyFrame(f, 1000 / tickRate, serverMs, this, this.interval());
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

/** Generated movement callback with independent source times and normalized XYZW rotation. */
export class MovementFrame {
  sampleTick = 0; batchTick = 0; changedMask = 0n;
  positionTick = 0; rotationTick = 0; stopTick = 0;
  stopX = 0; stopY = 0; stopZ = 0;
  baseline = false; hasPosition = false; hasRotation = false;
  readonly pose = new MovementSample();

  select(position: bigint, rotation: bigint, lag: number): void {
    this.hasPosition = this.changedMask === 0n || !!(this.changedMask & position);
    this.hasRotation = rotation !== 0n && (this.changedMask === 0n || !!(this.changedMask & rotation));
    this.positionTick = this.rotationTick = this.sampleTick;
    const age = Math.floor(lag / 2);
    if (!Number.isSafeInteger(lag) || age < 0 || age > this.sampleTick) return;
    if (lag % 2) this.rotationTick -= age;
    else this.positionTick -= age;
  }

  yaw(y: number): void {
    this.pose.qx = this.pose.qz = 0;
    this.pose.qy = Math.sin(y*Math.PI/360);
    this.pose.qw = Math.cos(y*Math.PI/360);
  }

  // Unity applies extrinsic rotations in Z, X, Y order.
  euler(x: number, y: number, z: number): void {
    const k = Math.PI/360;
    const sx = Math.sin(x*k), cx = Math.cos(x*k), sy = Math.sin(y*k), cy = Math.cos(y*k);
    const sz = Math.sin(z*k), cz = Math.cos(z*k);
    this.quaternion(cy*sx*cz+sy*cx*sz, sy*cx*cz-cy*sx*sz, cy*cx*sz-sy*sx*cz, cy*cx*cz+sy*sx*sz);
  }

  quaternion(x: number, y: number, z: number, w: number): void {
    this.pose.qx = x; this.pose.qy = y; this.pose.qz = z; this.pose.qw = w;
    normalize(this.pose);
  }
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

class PositionKey extends MovementSample {
  stop = false;
}

/** Per-entity 16-sample history. Reuse an output object for each presentation. */
export class MovementInterpolator {
  private readonly ring = Array.from({length: 16}, () => new PositionKey());
  private readonly rotations = Array.from({length: 16}, () => new MovementSample());
  private readonly input = new MovementSample();
  private readonly rotCorrection = new MovementSample();
  private rotFirst = 0;
  private rotCount = 0;
  private rotCorrecting = false;
  private rotRendered = false;
  private holdingFrom = 0;
  private readonly last = new MovementSample();
  private readonly correction = new MovementSample();
  private readonly actual = new MovementSample();
  private readonly right = new MovementSample();
  private first = 0;
  private count = 0;
  private rendered = false;
  private correcting = false;

  reset(): void {
    this.rotFirst = this.rotCount = this.first = this.count = 0;
    this.rotCorrecting = this.rotRendered = false;
    this.holdingFrom = 0;
    this.rendered = this.correcting = false;
  }

  private at(i: number): PositionKey { return this.ring[(this.first + i) & 15]; }

  private valid(s: MovementSample): boolean {
    return Number.isFinite(s.timeMs) && Number.isFinite(s.x) && Number.isFinite(s.y) && Number.isFinite(s.z) &&
      (!s.hasVelocity || (Number.isFinite(s.vx) && Number.isFinite(s.vy) && Number.isFinite(s.vz)));
  }

  /** @internal Used by PlaybackClock.applyFrame. */
  applyFrame(f: MovementFrame, scale: number, serverMs: number, clock: PlaybackClock, interval: number): boolean {
    if (!this.valid(f.pose)) return false;
    if (!f.sampleTick && !f.changedMask) this.reset();
    let accepted = !f.hasPosition && !f.hasRotation;
    const s = this.input;
    if (f.hasPosition) {
      if (f.stopTick > 0 && f.stopTick < f.positionTick && this.count && f.stopTick * scale >= this.at(this.count - 1).timeMs) {
        s.x = f.stopX; s.y = f.stopY; s.z = f.stopZ; s.timeMs = f.stopTick * scale;
        s.hasVelocity = true;
        s.vx = s.vy = s.vz = 0;
        this.applyPosition(s, true, serverMs, clock, interval, true);
      }
      copy(s, f.pose);
      s.timeMs = f.positionTick * scale;
      if (s.timeMs || !this.count || !f.sampleTick)
        accepted = this.applyPosition(s, f.baseline, serverMs, clock, interval, !!f.stopTick && f.stopTick === f.positionTick);
    }
    if (f.hasRotation) {
      copy(s, f.pose);
      if (!f.sampleTick) { this.rotFirst = this.rotCount = 0; this.rotCorrecting = this.rotRendered = false; }
      s.timeMs = f.rotationTick * scale;
      if (s.timeMs || !this.rotCount || !f.sampleTick)
        accepted = this.turn(s, clock, f.baseline, serverMs, interval) || accepted;
    }
    return accepted;
  }

  private applyPosition(s: MovementSample, baseline: boolean, serverMs: number, clock: PlaybackClock,
                        interval: number, stop: boolean): boolean {
    if (!this.valid(s) || s.timeMs < 0) return false;
    if (s.timeMs === 0) {
      this.count = this.first = this.holdingFrom = 0;
      this.correcting = this.rendered = false;
      this.seed(s, 0);
      return true;
    }
    const prev = this.count ? this.at(this.count - 1) : undefined;
    const fresh = !prev || s.timeMs > prev.timeMs;
    // Keep the rendered frame for correction if the first timed step is late.
    if (prev?.timeMs === 0) prev.timeMs = s.timeMs - interval;
    else if (prev && s.timeMs - prev.timeMs > interval &&
        (prev.stop || s.timeMs - prev.timeMs > Math.max(170, 3 * interval + 1)) && this.idleRestart(s, interval, baseline))
      this.seed(prev, s.timeMs - interval);
    if (!this.insert(s, stop)) return false;
    if (fresh && !baseline) clock.observe(s.timeMs, serverMs);
    return true;
  }

  private seed(s: MovementSample, time: number): void {
    const slot = this.actual;
    copy(slot, s);
    slot.timeMs = time;
    slot.hasVelocity = true;
    slot.vx = slot.vy = slot.vz = 0;
    this.insert(slot);
  }

  // A small physics adjustment can end a stop tick. Compare its speed with
  // the last moving segment before it, without borrowing an older sprint.
  private preStopSpeedSquared(interval: number): number {
    let speed2 = 0;
    for (let i = this.count - 1; i > 0; i--) {
      const a = this.at(i - 1), b = this.at(i);
      const gap = b.timeMs - a.timeMs;
      // Count the step leaving a stop, allowing 1 ms for rounding.
      // A longer gap can include time spent standing still.
      if (a.stop && gap > interval + 1) break;
      const x = b.x - a.x, y = b.y - a.y, z = b.z - a.z;
      const scale = 1000 / gap;
      const travel2 = x*x + y*y + z*z;
      speed2 = Math.max(speed2, travel2 * scale * scale);
      if (a.stop || (!b.stop && travel2 > 0)) break;
    }
    return speed2;
  }

  private idleRestart(s: MovementSample, interval: number, baseline: boolean): boolean {
    const p = this.actual;
    this.endpoint(this.count - 1, p);
    let speed2 = p.vx*p.vx + p.vy*p.vy + p.vz*p.vz;
    if (s.hasVelocity) speed2 = Math.max(speed2, s.vx*s.vx + s.vy*s.vy + s.vz*s.vz);
    const dx = s.x - p.x, dy = s.y - p.y, dz = s.z - p.z;
    let span = 2 * interval / 1000;
    if (this.at(this.count - 1).stop) {
      span = 1.25 * interval / 1000;
      if (speed2 === 0) speed2 = this.preStopSpeedSquared(interval);
    }
    // An isolated repair gives no evidence that the whole gap was idle.
    if (speed2 === 0) return !baseline;
    return dx*dx + dy*dy + dz*dz <= speed2 * span * span;
  }

  /** Reject poses older than either track without changing either endpoint. */
  push(s: MovementSample): boolean {
    return this.valid(s) && (!this.rotCount || s.timeMs >= this.rot(this.rotCount - 1).timeMs) &&
      this.insert(s) && this.turn(s, undefined, true, 0, 0);
  }

  private insert(s: MovementSample, stop = false): boolean {
    const latest = this.count ? this.at(this.count - 1).timeMs : -Infinity;
    if (s.timeMs < latest) return false;
    if (s.timeMs > latest) {
      if (this.count === 16) this.first = (this.first + 1) & 15;
      else this.count++;
    }
    const slot = this.at(this.count - 1);
    if (s.timeMs === latest && slot.stop) stop = true;
    if (stop) {
      s.hasVelocity = true;
      s.vx = s.vy = s.vz = 0;
    }
    if (s.timeMs === latest && s.x === slot.x && s.y === slot.y && s.z === slot.z && slot.stop === stop &&
        s.hasVelocity === slot.hasVelocity && s.vx === slot.vx && s.vy === slot.vy && s.vz === slot.vz) return true;
    copy(slot, s);
    slot.stop = stop;
    if (stop) {
      // Consume a late stop now so a restart in this batch blends from the hold.
      if (this.rendered && this.last.timeMs >= s.timeMs) {
        this.last.x = s.x; this.last.y = s.y; this.last.z = s.z;
        this.correcting = false;
        return true;
      }
      if (!this.holdingFrom || s.timeMs < this.holdingFrom) this.holdingFrom = s.timeMs;
    }
    // Derived tangents and same-time replacements can also revise the rendered segment.
    if (this.rendered && (this.last.timeMs > this.at(Math.max(0, this.count - 3)).timeMs || this.count === 1)) {
      this.evaluate(this.last.timeMs, this.actual);
      const c = this.correction;
      copy(c, this.last);
      c.x -= this.actual.x; c.y -= this.actual.y; c.z -= this.actual.z;
      // Ignore float32 tangent noise below one millionth of a world unit.
      this.correcting = Math.abs(c.x) > 1e-6 || Math.abs(c.y) > 1e-6 || Math.abs(c.z) > 1e-6;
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
        const dt = age > 50 && (a.vx || a.vy || a.vz) ? 0.05 * Math.exp((50 - age) / 50) : age / 1000;
        a.x += dt * a.vx; a.y += dt * a.vy; a.z += dt * a.vz;
      } else {
        const b = this.right;
        this.endpoint(i + 1, b);
        const span = (b.timeMs - a.timeMs) / 1000;
        const t = (ms - a.timeMs) / (b.timeMs - a.timeMs);
        a.x = hermite(a.x, b.x, a.vx, b.vx, span, t);
        a.y = hermite(a.y, b.y, a.vy, b.vy, span, t);
        a.z = hermite(a.z, b.z, a.vz, b.vz, span, t);
      }
    }
    a.timeMs = ms;
    a.hasVelocity = false;
    a.vx = a.vy = a.vz = 0;
  }

  private rot(i: number): MovementSample { return this.rotations[(this.rotFirst + i) & 15]; }

  private advanceRotation(): void {
    if (this.rotCount === 16) this.rotFirst = (this.rotFirst + 1) & 15;
    else this.rotCount++;
  }

  private turn(s: MovementSample, clock: PlaybackClock | undefined, baseline: boolean, serverMs: number, interval: number): boolean {
    const q = this.right;
    copy(q, s);
    normalize(q);
    const prev = this.rotCount ? this.rot(this.rotCount - 1) : undefined;
    if (prev && s.timeMs < prev.timeMs) return false;
    if (prev && s.timeMs === prev.timeMs) {
      if ((q.qx === prev.qx && q.qy === prev.qy && q.qz === prev.qz && q.qw === prev.qw) ||
          (q.qx === -prev.qx && q.qy === -prev.qy && q.qz === -prev.qz && q.qw === -prev.qw)) return true;
    } else {
      if (clock && prev) {
        if (!prev.timeMs) prev.timeMs = s.timeMs - interval;
        else if (s.timeMs - prev.timeMs > Math.max(170, 3 * interval + 1)) {
          // A new hold preserves the endpoint of the completed turn.
          if (this.rotCount > 1) {
            const gap = prev.timeMs - this.rot(this.rotCount - 2).timeMs;
            if (gap <= 3 * interval + 1) interval = Math.max(interval, gap);
          }
          this.advanceRotation();
          const hold = this.rot(this.rotCount - 1);
          copy(hold, prev);
          hold.timeMs = s.timeMs - interval;
        }
      }
      this.advanceRotation();
      if (!baseline) clock?.observe(s.timeMs, serverMs, true);
    }
    copy(this.rot(this.rotCount - 1), q);
    if (this.rotRendered && (this.rotCount === 1 || this.last.timeMs > this.rot(this.rotCount - 2).timeMs)) {
      this.rotationAt(this.last.timeMs, this.actual);
      this.rotCorrection.timeMs = this.last.timeMs;
      compose(this.rotCorrection, this.last, this.actual, true);
      this.rotCorrecting = Math.abs(this.rotCorrection.qw) < 1 - 1e-14;
    }
    return true;
  }

  private rotationAt(ms: number, out: MovementSample): void {
    let i = this.rotCount - 1;
    while (i > 0 && this.rot(i).timeMs > ms) i--;
    const a = this.rot(i);
    out.qx = a.qx; out.qy = a.qy; out.qz = a.qz; out.qw = a.qw;
    if (i + 1 < this.rotCount && ms > a.timeMs) {
      const b = this.rot(i + 1);
      mix(out, b, (ms - a.timeMs) / (b.timeMs - a.timeMs));
    }
  }

  /** Write position and rotation into out. Return false until a sample arrives. */
  sample(ms: number, out: MovementSample): boolean {
    if ((!this.count && !this.rotCount) || !Number.isFinite(ms)) return false;
    if (this.count) this.evaluate(ms, out);
    else { out.timeMs = ms; out.x = out.y = out.z = 0; out.hasVelocity = false; out.vx = out.vy = out.vz = 0; }
    out.qx = out.qy = out.qz = 0; out.qw = 1;
    if (this.holdingFrom && ms >= this.holdingFrom) { this.correcting = false; this.holdingFrom = 0; }
    if (this.correcting) {
      const c = this.correction;
      const weight = Math.exp(-Math.max(0, ms - c.timeMs) / 50);
      if (weight < 0.001) this.correcting = false;
      else {
        out.x += c.x * weight; out.y += c.y * weight; out.z += c.z * weight;
      }
    }
    if (this.rotCount) {
      this.rotationAt(ms, out);
      if (this.rotCorrecting) {
        const c = this.rotCorrection;
        const weight = Math.exp(-Math.max(0, ms - c.timeMs) / 50);
        if (weight < 0.001) this.rotCorrecting = false;
        else {
          const delta = this.actual;
          delta.qx = delta.qy = delta.qz = 0;
          delta.qw = 1;
          mix(delta, c, weight);
          compose(out, delta, out, false);
        }
      }
    }
    copy(this.last, out);
    this.rendered = this.count !== 0;
    this.rotRendered = this.rotCount !== 0;
    return true;
  }
}
