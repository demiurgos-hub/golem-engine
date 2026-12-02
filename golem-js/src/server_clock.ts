/**
 * Estimates the server's current tick from the ServerTick frames a Golem
 * server sends with `ServerConfig.SendServerTicks`: one leads every
 * replication batch on the reliable stream, and an idle session gets one
 * about once per second.
 *
 * Each frame is a sample of the server clock as seen by the client. The
 * least-delayed sample of the last two seconds sets the target offset between
 * the server and the local clock, so network and frame jitter do not move it;
 * the estimate then approaches the target smoothly (time constant 250 ms) and
 * never goes back. The estimate tracks the server with the least delay seen
 * recently, so it trails the server's real tick by about the one-way network
 * latency, the same delay with which its updates arrive; it never runs behind
 * the last received tick.
 *
 * Times are milliseconds from any monotonic clock (GameClient uses
 * `performance.now()`); a caller must pass every method times from the same
 * clock.
 */
export class ServerTickClock {
  private _tick: number | undefined;
  private _rate = 0;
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
    const offset = serverMs - now;
    const window = this._window;
    while (window.length > 0 && window[window.length - 1].offset <= offset) {
      window.pop();
    }
    window.push({ at: now, offset });
    if (this._tick === undefined) {
      this._server = serverMs;
      this._at = now;
    } else {
      this._advance(now);
    }
    this._tick = this._tick === undefined ? tick : Math.max(this._tick, tick);
    // The server has reached every tick it sent.
    this._server = Math.max(this._server, (this._tick * 1000) / tickRate);
  }

  /**
   * Estimated server tick at local time `now`, fractional (12.5 is half way
   * through tick 12), or undefined before the first ServerTick. Successive
   * calls never return a smaller value, also when `now` goes back.
   */
  estimate(now: number): number | undefined {
    if (this._tick === undefined) {
      return undefined;
    }
    this._advance(now);
    return (this._server * this._rate) / 1000;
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
    this._window = [];
    this._server = 0;
    this._at = 0;
  }

  private _advance(now: number): void {
    const dt = now - this._at;
    if (!(dt > 0)) {
      return;
    }
    const window = this._window;
    while (window.length > 1 && window[0].at < now - offsetWindowMs) {
      window.shift();
    }
    const target = now + window[0].offset;
    const predicted = this._server + dt;
    const error = target - predicted;
    const next = error > snapMs
      ? target
      : predicted + error * (1 - Math.exp(-dt / smoothingMs));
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
