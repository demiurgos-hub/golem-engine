/**
 * Estimates the server's current tick from the ServerTick frames a Golem
 * server sends with `ServerConfig.SendServerTicks`: one starts the first
 * reliable stream message of each tick, and an idle session gets one about
 * once per second.
 *
 * Each frame is a sample of the server clock as seen by the client. The
 * least-delayed sample of the last two seconds sets the target offset between
 * the server and the local clock, so network and frame jitter do not move it.
 * The estimate approaches the target smoothly (time constant 250 ms), or
 * jumps to it when it is more than a second ahead, never decreases while
 * ticks keep arriving and is never more than one tick behind the last
 * received tick. It trails the server by about the one-way network latency,
 * the same delay with which its updates arrive.
 *
 * Without ticks the estimate runs on for at most two seconds past the last
 * received tick and then holds; `stale` reports this. The first tick after
 * two seconds or more without one, or at a local time more than 250 ms
 * before one the estimator already reached (the clock went back), re-anchors the estimate on
 * that tick, which may move it back: a paused server, a delayed receive queue
 * (a background browser tab) or a clock step never leaves it ahead.
 *
 * Times are milliseconds from any monotonic clock (GameClient uses
 * `performance.now()`); a caller must pass every method times from the same
 * clock.
 */
export class ServerTickClock {
  private _tick: number | undefined;
  private _rate = 0;
  /** Local time the last ServerTick arrived. */
  private _arrived = 0;
  /** Samples (local time, server ms minus local ms) whose offsets decrease. */
  private _window: { at: number; offset: number }[] = [];
  /** Estimated server ms at _at local ms. */
  private _server = 0;
  private _at = 0;

  /** Tick of the last received ServerTick, or undefined before the first. */
  get tick(): number | undefined {
    return this._tick;
  }

  /** Server ticks per second, or undefined before the first ServerTick. */
  get tickRate(): number | undefined {
    return this._tick === undefined ? undefined : this._rate;
  }

  /**
   * Record a ServerTick received at local time `now`. A frame without a
   * positive tick rate is ignored; a changed rate restarts the estimate.
   */
  observe(tick: number, tickRate: number, now: number): void {
    if (!(tickRate > 0) || !Number.isFinite(tick) || !Number.isFinite(now)) {
      return;
    }
    if (tickRate !== this._rate) {
      this.reset();
      this._rate = tickRate;
    }
    const serverMs = (tick * 1000) / tickRate;
    const known = this._tick !== undefined;
    // _at is the latest local time the estimator reached (>= _arrived); a
    // read slightly ahead of a tick's arrival stamp is not a clock step.
    if (!known || now - this._arrived >= maxSilenceMs || now < this._at - rollbackMs) {
      // First tick, or the first after a gap or a clock step: anchor here.
      this._window = [{ at: now, offset: serverMs - now }];
      this._server = serverMs;
      this._at = now;
      this._tick = known ? Math.max(this._tick!, tick) : tick;
      this._arrived = now;
      return;
    }
    const offset = serverMs - now;
    const window = this._window;
    while (window.length > 0 && window[window.length - 1].offset <= offset) {
      window.pop();
    }
    window.push({ at: now, offset });
    this._tick = Math.max(this._tick!, tick);
    this._arrived = now;
    this._advance(now);
    // At most one tick behind the last received tick: a target less than a
    // second ahead is approached smoothly, but not from further back.
    this._server = Math.max(this._server, ((this._tick - 1) * 1000) / this._rate);
  }

  /**
   * Estimated server tick at local time `now`, fractional (12.5 is half way
   * through tick 12), or undefined before the first ServerTick. Successive
   * calls never return a smaller value, also when `now` goes back, until a
   * tick re-anchors the estimate.
   */
  estimate(now: number): number | undefined {
    if (this._tick === undefined) {
      return undefined;
    }
    this._advance(now);
    return (this._server * this._rate) / 1000;
  }

  /**
   * Whether no ServerTick arrived in the two seconds up to `now`, so the
   * estimate holds at most two seconds past the last tick instead of
   * following the server. True before the first ServerTick.
   */
  stale(now: number): boolean {
    return this._tick === undefined || now - this._arrived >= maxSilenceMs;
  }

  /**
   * Local time at which the estimate reaches `tick` at the current offset
   * (in the past for a tick already reached), or undefined before the first
   * ServerTick.
   */
  tickTime(tick: number): number | undefined {
    if (this._tick === undefined) {
      return undefined;
    }
    return this._at + (tick * 1000) / this._rate - this._server;
  }

  /** Forget every sample, as on a new connection. */
  reset(): void {
    this._tick = undefined;
    this._rate = 0;
    this._arrived = 0;
    this._window = [];
    this._server = 0;
    this._at = 0;
  }

  private _advance(now: number): void {
    const dt = now - this._at;
    // Time going back changes nothing; no time passing can still snap, as
    // when a burst of ticks arrives at once.
    if (!(dt >= 0)) {
      return;
    }
    const window = this._window;
    while (window.length > 1 && window[0].at < now - offsetWindowMs) {
      window.shift();
    }
    const target = now + window[0].offset;
    const predicted = this._server + dt;
    const error = target - predicted;
    let next = error > snapMs
      ? target
      : predicted + error * (1 - Math.exp(-dt / smoothingMs));
    // Run on at most maxSilenceMs past the last tick.
    next = Math.min(next, (this._tick! * 1000) / this._rate + maxSilenceMs);
    this._server = Math.max(this._server, next);
    this._at = now;
  }
}

/** How long a sample bounds the offset. */
const offsetWindowMs = 2000;
/** Time constant with which the estimate approaches the target. */
const smoothingMs = 250;
/** A target further ahead than this is taken at once. */
const snapMs = 1000;
/**
 * How far the estimate runs past the last tick, and how long without a tick
 * makes it stale and re-anchors it on the next one.
 */
const maxSilenceMs = 2000;
/** A tick this much before the time the estimator reached is a clock step. */
const rollbackMs = 250;
