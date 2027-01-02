import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { MovementFrame, MovementInterpolator, MovementSample, PlaybackClock } from "../dist/index.js";

test("shared movement and playback trace", () => {
  const csv = readFileSync(new URL("../../internal/netwire/testdata/movement.csv", import.meta.url), "utf8");
  const m = new MovementInterpolator(), peer = new MovementInterpolator(), c = new PlaybackClock(), out = new MovementSample();
  assert.equal(m.sample(0, out), false);
  for (const line of csv.trim().split(/\r?\n/)) {
    if (line.startsWith("#")) continue;
    const [op, time, x, v, z, w, ...extra] = line.split(",");
    const near = (a,b) => assert.ok(Math.abs(a - Number(b)) < 1e-8, line + " got " + a);
    switch (op) {
      case "reset": m.reset(); peer.reset(); break;
      case "clock": c.intervalMs = +time; c.reset(); break;
      case "peer":
      case "apply":
        assert.ok(c.applyFrame(op === "peer" ? peer : m, Object.assign(new MovementFrame(), {
          hasPosition:true, sampleTick:+time, positionTick:+time, baseline:!!+v, pose:Object.assign(new MovementSample(), {
          timeMs:+time, x:+x, hasVelocity:extra.length > 0, vx:+extra[0] || 0,
        }) }), 1000, +z));
        near(c.delayMs,w);
        break;
      case "stale-frame":
      case "frame": {
        const f = new MovementFrame();
        f.sampleTick = +time; f.changedMask = BigInt(z);
        f.stopTick = +extra[0]; f.stopX = +extra[1]; f.baseline = !!+extra[2];
        f.select(1n, 2n, +w);
        f.pose.x = +x; f.yaw(+v);
        if (extra.length > 3) { f.pose.hasVelocity = true; f.pose.vx = +extra[3]; }
        assert.equal(c.applyFrame(m, f, 1000, +time), op === "frame", line);
        break;
      }
      case "euler": {
        const f = new MovementFrame();
        f.euler(+time, +x, +v);
        const check = () => [f.pose.qx,f.pose.qy,f.pose.qz,f.pose.qw].forEach((a,i) => near(a,[z,w,...extra][i]));
        check();
        f.quaternion(2*z,2*w,2*extra[0],2*extra[1]);
        check();
        break;
      }
      case "push":
        assert.ok(m.push(Object.assign(new MovementSample(), {
          timeMs: +time, x: +x, hasVelocity: v !== "-", vx: v === "-" ? 0 : +v, qz: +z, qw: +w,
          y: +extra[0] || 0, z: +extra[1] || 0, qx: +extra[2] || 0, qy: +extra[3] || 0,
        })));
        break;
      case "reject": assert.equal(m.push(Object.assign(new MovementSample(), {timeMs:+time, x:+x})), false); break;
      case "frames":
        for (let i = 0; i < +x; i++) {
          assert.ok(m.sample(c.advance(+time + i * 1000 / 120), out));
          near(out.x, +v + i * +z);
        }
        break;
      case "sample": assert.ok(m.sample(+time, out)); near(out.x,x); near(out.qz,v);
        if (z !== undefined) [out.y,out.z,out.qx,out.qy,out.qw].forEach((a,i) => near(a,[z,w,...extra][i]));
        break;
      case "observe": c.observe(+time,+x); near(c.delayMs,v); break;
      case "advance": near(c.advance(+time),x); break;
      default: assert.fail(line);
    }
  }
});

test("invalid lag leaves both source ticks intact", () => {
  const frame = new MovementFrame();
  frame.sampleTick = 200;
  for (const lag of [NaN, Infinity, -1, 0.5, 402]) {
    frame.select(1n, 2n, lag);
    assert.equal(frame.positionTick, 200);
    assert.equal(frame.rotationTick, 200);
  }
});
