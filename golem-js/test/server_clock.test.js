import assert from "node:assert/strict";
import test from "node:test";
import { GameClient, PbWriter, ServerTickClock } from "../dist/index.js";

const near = (got, want, eps, msg) =>
  assert.ok(Math.abs(got - want) <= eps, `${msg ?? ""} got ${got}, want ${want} ± ${eps}`);

// Deterministic jitter in [0, 1).
function rng(seed) {
  let s = seed >>> 0;
  return () => ((s = (s * 1664525 + 1013904223) >>> 0) / 2 ** 32);
}

test("ServerTickClock is undefined before the first tick and then follows the server", () => {
  const clock = new ServerTickClock();
  assert.equal(clock.tick, undefined);
  assert.equal(clock.tickRate, undefined);
  assert.equal(clock.estimate(0), undefined);
  assert.equal(clock.tickTime(10), undefined);
  clock.observe(100, 20, 5000);
  assert.equal(clock.tick, 100);
  assert.equal(clock.tickRate, 20);
  assert.equal(clock.estimate(5000), 100);
  near(clock.estimate(5500), 110, 1e-9, "half a second at 20 Hz");
  near(clock.tickTime(120), 6000, 1e-9);
  near(clock.tickTime(100), 5000, 1e-9, "a reached tick maps to the past");
});

test("ServerTickClock smooths jittered arrivals to the least-delayed one and never goes back", () => {
  const clock = new ServerTickClock();
  const random = rng(7);
  const rate = 20;
  const minDelay = 30;
  let last = -Infinity;
  // Server tick n happens at server time n * 50 ms; the client clock is
  // 10 s behind. Each frame arrives 30-150 ms late, out of tick order never.
  let arrived = -Infinity;
  for (let n = 1; n <= 400; n++) {
    arrived = Math.max(arrived, n * 50 - 10000 + minDelay + random() * 120);
    clock.observe(n, rate, arrived);
    // Read the estimate a few times between frames, as frames render.
    for (let k = 0; k < 3; k++) {
      const now = arrived + k * 16;
      const estimate = clock.estimate(now);
      assert.ok(estimate >= last, `estimate went back from ${last} to ${estimate}`);
      last = estimate;
      if (n > 60) {
        // The truth seen with the least delay: (now + 10000 - 30) / 50.
        near(estimate, (now + 10000 - minDelay) / 50, 0.75, `tick ${n}`);
      }
    }
    if (n > 60) {
      assert.ok(clock.estimate(arrived) > n - 1, "trails the last tick by less than a tick");
    }
    assert.equal(clock.stale(arrived), false);
  }
});

test("ServerTickClock never decreases when the offset falls or time goes back", () => {
  const clock = new ServerTickClock();
  // A first sample with no delay, then every sample 400 ms late: once the
  // fast sample leaves the window the target falls behind the estimate.
  clock.observe(10, 10, 1000);
  let last = clock.estimate(1000);
  for (let t = 1100; t < 8000; t += 100) {
    clock.observe(Math.floor((t - 400) / 100), 10, t);
    const estimate = clock.estimate(t);
    assert.ok(estimate >= last, `${estimate} < ${last} at ${t}`);
    last = estimate;
  }
  near(last, (8000 - 100 - 400) / 100, 0.5, "converged onto the slower offset");
  assert.equal(clock.estimate(500), last, "an earlier time returns the last estimate");
});

test("ServerTickClock takes a target more than a second ahead at once and approaches a near one", () => {
  const clock = new ServerTickClock();
  clock.observe(100, 20, 0);
  clock.observe(160, 20, 100); // 3 s of server time in 100 ms
  near(clock.estimate(100), 160, 1e-9, "snapped");
  // A small step ahead is approached smoothly: the estimate stays below the
  // newest tick, which a floor at the last received tick would not allow.
  clock.observe(164, 20, 200);
  const estimate = clock.estimate(200);
  assert.ok(estimate > 162 && estimate < 163.5, `smoothed estimate ${estimate}`);
  near(clock.estimate(1200), 164 + 20, 0.05, "converged a second later");
});

test("ServerTickClock holds and turns stale after two silent seconds, then re-anchors", () => {
  const clock = new ServerTickClock();
  clock.observe(100, 20, 0);
  assert.equal(clock.stale(1999), false);
  near(clock.estimate(1000), 120, 1e-9, "runs on while ticks may still come");
  // A minute without ticks: the estimate stops two seconds past tick 100.
  assert.equal(clock.stale(60000), true);
  near(clock.estimate(60000), 140, 1e-9, "capped two seconds past the last tick");
  // Ticks resume at 120: the estimate re-anchors there instead of staying
  // at 140, and follows the new ticks.
  clock.observe(120, 20, 60000);
  assert.equal(clock.stale(60000), false);
  near(clock.estimate(60000), 120, 1e-9, "re-anchored on the resumed tick");
  for (let n = 121; n <= 130; n++) clock.observe(n, 20, 60000 + (n - 120) * 50);
  near(clock.estimate(60500), 130, 0.5, "follows the resumed ticks");
});

test("ServerTickClock re-anchors at the edges and stays within a tick of the newest tick", () => {
  let clock = new ServerTickClock();
  clock.observe(100, 20, 0);
  near(clock.estimate(2000), 140, 1e-9, "at the cap");
  clock.observe(101, 20, 2000);
  near(clock.estimate(2000), 101, 1e-9, "re-anchored after exactly two silent seconds");

  clock = new ServerTickClock();
  clock.observe(100, 20, 0);
  near(clock.estimate(1900), 138, 1e-9, "read at 1900 ms");
  clock.observe(101, 20, 1000);
  near(clock.estimate(1000), 101, 1e-9, "re-anchored after the clock went back to 1000 ms");

  clock = new ServerTickClock();
  clock.observe(100, 20, 0);
  for (let n = 101; n <= 120; n++) clock.observe(n, 20, 0);
  const burst = clock.estimate(0);
  assert.ok(burst >= 119 && burst <= 120, `same-time burst through 120: ${burst}`);

  // A step back of less than 250 ms is a late read, not a clock step.
  clock = new ServerTickClock();
  clock.observe(100, 20, 0);
  const read = clock.estimate(1900);
  clock.observe(101, 20, 1800);
  assert.ok(clock.estimate(1800) >= read, "a late read held the estimate");

  // A background tab: thirty seconds of ticks arrive at once.
  clock = new ServerTickClock();
  clock.observe(100, 20, 0);
  for (let n = 101; n <= 700; n++) clock.observe(n, 20, 30000);
  const caught = clock.estimate(30000);
  assert.ok(caught >= 699 && caught <= 700, `background burst: ${caught}`);
  near(clock.estimate(31250), 725, 0.2, "caught up smoothly");
});

test("ServerTickClock restarts on a new rate and on reset, and ignores a missing rate", () => {
  const clock = new ServerTickClock();
  clock.observe(100, 20, 0);
  clock.observe(5, 0, 50);
  assert.equal(clock.tick, 100);
  clock.observe(30, 60, 100);
  assert.equal(clock.tick, 30);
  assert.equal(clock.tickRate, 60);
  assert.equal(clock.estimate(100), 30);
  clock.reset();
  assert.equal(clock.tick, undefined);
  assert.equal(clock.estimate(200), undefined);
});

function serverTick(tick, rate) {
  return new PbWriter().tag(1, 0).uint64(tick).tag(2, 0).uint32(rate).tag(9, 0).uint32(1).finish();
}

function message(...fields) {
  const w = new PbWriter();
  for (const [field, payload] of fields) w.tag(field, 2).bytes(payload);
  return w.finish();
}

function receiver() {
  let receive, eventual;
  let now = 0;
  const seen = [];
  const client = new GameClient({
    entityManager: { applyUpdate: () => seen.push(client.serverTick), get() {} },
    decode: b => b,
    encode: () => new Uint8Array(),
    encodePacket: () => new Uint8Array(),
    now: () => now,
    createChannel: () => ({ onMessage: fn => receive = fn, onEventualStateMessage: fn => eventual = fn, send() {}, onClose() {}, onOpen() {}, close() {} }),
  });
  client.connect("wss://example.test");
  return { receive: bytes => receive(bytes), eventual, seen, client, setNow: t => { now = t; } };
}

test("GameClient exposes the tick of the batch while its updates apply", () => {
  const { receive, seen, client, setNow } = receiver();
  assert.equal(client.serverTick, undefined);
  assert.equal(client.estimateServerTick(), undefined);
  receive(message([1, new Uint8Array([1])]));
  assert.deepEqual(seen, [undefined], "servers without ticks leave it undefined");
  setNow(1000);
  receive(message([7, serverTick(40, 20)], [1, new Uint8Array([1])], [1, new Uint8Array([2])]));
  setNow(1050);
  receive(message([7, serverTick(41, 20)], [1, new Uint8Array([3])]));
  assert.deepEqual(seen, [undefined, 40, 40, 41]);
  assert.equal(client.serverTickRate, 20);
  near(client.estimateServerTick(), 41, 1e-9);
  near(client.estimateServerTick(1100), 42, 0.2);
  near(client.serverTickTime(41), 1050, 1e-9);
  assert.equal(client.isServerTickStale(), false);
  assert.equal(client.isServerTickStale(4000), true);
  // A heartbeat on its own moves serverTick too.
  setNow(2050);
  receive(message([7, serverTick(61, 20)]));
  assert.equal(client.serverTick, 61);
  near(client.estimateServerTick(), 61, 0.2);
});

test("GameClient forgets the server tick on disconnect and reconnect", () => {
  const { receive, client } = receiver();
  receive(message([7, serverTick(500, 30)]));
  assert.equal(client.serverTick, 500);
  client.disconnect();
  assert.equal(client.serverTick, undefined);
  assert.equal(client.estimateServerTick(), undefined);
  assert.equal(client.isServerTickStale(), true);
  client.connect("wss://example.test");
  assert.equal(client.serverTick, undefined);
  assert.equal(client.serverTickRate, undefined);
});

test("timed state unwraps batch ticks once and preserves sample age", () => {
  const {client,receive,eventual} = receiver();
  const seen = [];
  client.entities.applyCompactUpdate = () => seen.push("ordinary");
  client.entities.applyTimedCompactUpdate = (_, b, s) => seen.push([b, s]);
  receive(message([7, serverTick(4294967294, 60)]));
  eventual(Uint8Array.of(0,4,128,1,7, 0,0,0,1,8, 255,255,0,1,9, 0,0,0,2));
  assert.equal(client.serverTick, 4294967298);
  assert.deepEqual(seen, [[4294967298,4294967295],"ordinary",[4294967298,0]]);
});

test("a datagram before the first clock uses the stream epoch", () => {
  const {client,receive,eventual} = receiver();
  const seen = [];
  client.entities.applyCompactUpdate = () => assert.fail("lost timing");
  client.entities.applyTimedCompactUpdate = (_, b, s) => seen.push([b, s]);
  eventual(Uint8Array.of(0,4,128,1,7,0,0,0,2));
  assert.deepEqual(seen, []);
  receive(message([4, new Uint8Array()], [5, new Uint8Array()]));
  assert.deepEqual(seen, []);
  receive(message([7, serverTick(4294967294, 60)]));
  assert.deepEqual(seen, [[4294967298,4294967295]]);
});

test("disconnect drops unanchored movement", () => {
  const {client,receive,eventual} = receiver();
  client.entities.applyCompactUpdate = () => assert.fail("stale movement");
  eventual(Uint8Array.of(0,4,128,1,7,0,0,0,2));
  client.entities.applyTimedCompactUpdate = () => assert.fail("stale timed movement");
  client.disconnect();
  client.connect("wss://example.test");
  eventual(Uint8Array.of(0,4,128,1,7,0,0,0,2)); // old channel
  receive(message([7, serverTick(4,60)]));
  assert.equal(client._heldBatches.length, 0);
});
