import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { MovementInterpolator, MovementSample, PlaybackClock } from "../dist/index.js";

test("shared movement and playback trace", () => {
  const csv = readFileSync(new URL("../../internal/netwire/testdata/movement.csv", import.meta.url), "utf8");
  const m = new MovementInterpolator(), c = new PlaybackClock(), out = new MovementSample();
  assert.equal(m.sample(0, out), false);
  for (const line of csv.trim().split(/\r?\n/)) {
    if (line.startsWith("#")) continue;
    const [op, time, x, v, z, w] = line.split(",");
    const near = (a,b) => assert.ok(Math.abs(a - Number(b)) < 1e-8, line + " got " + a);
    switch (op) {
      case "reset": m.reset(); break;
      case "push":
        assert.ok(m.push(Object.assign(new MovementSample(), {
          timeMs: +time, x: +x, hasVelocity: v !== "-", vx: v === "-" ? 0 : +v, qz: +z, qw: +w,
        })));
        break;
      case "reject": assert.equal(m.push(Object.assign(new MovementSample(), {timeMs:+time, x:+x})), false); break;
      case "sample": assert.ok(m.sample(+time, out)); near(out.x,x); near(out.qz,v); break;
      case "observe": c.observe(+time,+x); near(c.delayMs,v); break;
      case "advance": near(c.advance(+time),x); break;
      default: assert.fail(line);
    }
  }
});
