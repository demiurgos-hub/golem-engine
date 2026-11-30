import assert from "node:assert/strict";
import test from "node:test";
import { MessageChannel } from "node:worker_threads";

import { GameClient, PbWriter, configureTransportWorker, createChannel } from "../dist/index.js";
import { runTransportWorkerHost } from "../dist/transport_worker_host.js";

// --- fakes --------------------------------------------------------------

function delay(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function waitFor(predicate, timeoutMs = 2000) {
  const deadline = Date.now() + timeoutMs;
  while (!predicate()) {
    if (Date.now() > deadline) {
      throw new Error("waitFor timed out");
    }
    await delay(2);
  }
}

class MockReadableQueue {
  constructor() {
    this.items = [];
    this.waiters = [];
  }

  push(value) {
    if (this.waiters.length > 0) {
      this.waiters.shift()({ value, done: false });
      return;
    }
    this.items.push(value);
  }

  getReader() {
    return {
      read: () => {
        if (this.items.length > 0) {
          return Promise.resolve({ value: this.items.shift(), done: false });
        }
        return new Promise((resolve) => this.waiters.push(resolve));
      },
      releaseLock() {},
    };
  }
}

class MockWritableQueue {
  constructor(target, onWrite) {
    this.target = target;
    this.onWrite = onWrite;
  }

  getWriter() {
    return {
      write: async (value) => {
        const bytes = new Uint8Array(value);
        this.target.push(bytes);
        this.onWrite?.(bytes);
      },
      releaseLock() {},
    };
  }
}

class FakeWebTransport {
  static instances = [];
  static onDatagramWrite = undefined;

  constructor(url, options) {
    this.url = url;
    this.options = options;
    this.datagramWrites = [];
    this.streamWrites = [];
    this.datagramReadable = new MockReadableQueue();
    this.streamReadable = new MockReadableQueue();
    this.datagrams = {
      readable: this.datagramReadable,
      writable: new MockWritableQueue(this.datagramWrites, (bytes) => FakeWebTransport.onDatagramWrite?.(bytes)),
    };
    this.ready = Promise.resolve();
    this.closed = new Promise((resolve) => {
      this._resolveClosed = resolve;
    });
    FakeWebTransport.instances.push(this);
  }

  async createBidirectionalStream() {
    return {
      readable: this.streamReadable,
      writable: new MockWritableQueue(this.streamWrites),
    };
  }

  close(info = { closeCode: 0, reason: "" }) {
    this.closeInfo = info;
    this._resolveClosed?.(info);
  }
}

class RejectingWebTransport extends FakeWebTransport {
  constructor(url, options) {
    super(url, options);
    this.ready = Promise.reject(new Error(`WebTransport connection to '${url}' failed`));
  }
}

class UnauthorizedWebTransport extends FakeWebTransport {
  constructor(url, options) {
    super(url, options);
    this.ready = Promise.reject(new Error("handshake failed: status 401"));
  }
}

class FakeWebSocket {
  static OPEN = 1;
  static CLOSED = 3;
  static instances = [];

  constructor(url) {
    this.url = url;
    this.readyState = 0;
    this.sent = [];
    FakeWebSocket.instances.push(this);
  }

  send(data) {
    this.sent.push(new Uint8Array(data));
  }

  close() {
    this.readyState = FakeWebSocket.CLOSED;
    this.onclose?.({ code: 1000, reason: "", wasClean: true });
  }
}

/** Host side of a MessageChannel, shaped like the worker global scope. */
function hostPort(port, timeline) {
  return {
    postMessage(message, transfer) {
      timeline?.push({ event: "post", type: message.type, batch: message.batch?.length ?? 0 });
      port.postMessage(message, transfer);
    },
    addEventListener(type, listener) {
      port.on(type, (data) => listener({ data }));
    },
  };
}

/** Main side of a MessageChannel, shaped like a Worker; runs the real host on the other end. */
class FakeWorker {
  static instances = [];

  constructor({ host = true, timeline, stubHost } = {}) {
    const { port1, port2 } = new MessageChannel();
    this.port = port1;
    this.hostSide = port2;
    this.listeners = { message: [], error: [], messageerror: [] };
    this.frozen = false;
    this.held = [];
    this.terminated = false;
    this.received = [];
    port1.on("message", (data) => {
      if (this.frozen) {
        this.held.push(data);
        return;
      }
      this._deliver(data);
    });
    if (host) {
      runTransportWorkerHost(hostPort(port2, timeline));
    } else if (stubHost) {
      port2.on("message", (data) => stubHost(data, (message) => port2.postMessage(message)));
      port2.postMessage({ type: "hello" });
    } else {
      port2.on("message", (data) => this.received.push(data));
    }
    FakeWorker.instances.push(this);
  }

  _deliver(data) {
    for (const listener of this.listeners.message) listener({ data });
  }

  freeze() {
    this.frozen = true;
  }

  thaw() {
    this.frozen = false;
    for (const data of this.held.splice(0)) this._deliver(data);
  }

  fail() {
    for (const listener of this.listeners.error) listener({ type: "error", message: "boom" });
  }

  postMessage(message, transfer) {
    if (!this.terminated) this.port.postMessage(message, transfer);
  }

  terminate() {
    this.terminated = true;
    this.port.close();
    this.hostSide.close();
  }

  addEventListener(type, listener) {
    this.listeners[type].push(listener);
  }
}

function withGlobals(t, globals) {
  const previous = {};
  for (const [key, value] of Object.entries(globals)) {
    previous[key] = globalThis[key];
    globalThis[key] = value;
  }
  t.after(() => {
    for (const [key, value] of Object.entries(previous)) {
      if (value === undefined) delete globalThis[key];
      else globalThis[key] = value;
    }
    configureTransportWorker();
    FakeWebTransport.onDatagramWrite = undefined;
    for (const worker of FakeWorker.instances.splice(0)) {
      if (!worker.terminated) worker.terminate();
    }
  });
}

function useFakeWorkers(t, options = {}) {
  withGlobals(t, { WebTransport: options.WebTransport ?? FakeWebTransport, WebSocket: FakeWebSocket });
  const created = [];
  configureTransportWorker({
    createWorker: () => {
      const worker = new FakeWorker(options.worker ?? {});
      created.push(worker);
      return worker;
    },
  });
  return created;
}

function streamChunk(payload) {
  const out = new Uint8Array(4 + payload.byteLength);
  new DataView(out.buffer).setUint32(0, payload.byteLength, false);
  out.set(payload, 4);
  return out;
}

function encodeDatagramPacket(packet) {
  let size = 21 + 1;
  if (packet.lane === 2) size += 2;
  else if (packet.lane === 3) size += 4;
  else if (packet.lane === 4) size += 8;
  size += packet.payload.byteLength;
  const out = new Uint8Array(size);
  const view = new DataView(out.buffer);
  view.setUint16(0, packet.packetSeq, false);
  view.setUint16(2, 0, false);
  view.setUint8(20, 0);
  let offset = 21;
  view.setUint8(offset++, packet.lane);
  if (packet.lane === 2) {
    view.setUint16(offset, packet.messageID, false);
    offset += 2;
  } else if (packet.lane === 3) {
    view.setUint16(offset, packet.messageID, false);
    view.setUint16(offset + 2, packet.orderedSeq, false);
    offset += 4;
  } else if (packet.lane === 4) {
    view.setBigUint64(offset, packet.stateToken ?? 0n, false);
    offset += 8;
  }
  out.set(packet.payload, offset);
  return out;
}

function acknowledges(bytes, packetSeq) {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const ackSeq = view.getUint16(2, false);
  if (ackSeq === packetSeq) return true;
  const delta = (ackSeq - packetSeq) & 0xffff;
  if (delta === 0 || delta > 128) return false;
  const bit = delta - 1;
  return (view.getUint32(4 + Math.floor(bit / 32) * 4, false) & (1 << (bit % 32))) !== 0;
}

function isAckOnly(bytes) {
  return (bytes[20] & 1) !== 0;
}

function minimalClient() {
  return new GameClient({
    entityManager: { applyUpdate() {}, applyCompactUpdate() {}, get() { return undefined; } },
    decode: (bytes) => bytes,
    encode: () => new Uint8Array(0),
    encodePacket: (frames) => {
      const w = new PbWriter();
      for (const frame of frames) w.tag(1, 2).bytes(frame);
      return w.finish();
    },
  });
}

function fallbackPlan() {
  return {
    candidates: [
      { transport: "webtransport", url: "https://example.test/api/wt" },
      { transport: "websocket", url: "wss://example.test/api/ws" },
    ],
  };
}

// --- tests --------------------------------------------------------------

test("createChannel runs WebTransport in the configured worker and relays stream and datagram records in order", async (t) => {
  const timeline = [];
  const workers = useFakeWorkers(t, { worker: { timeline } });
  FakeWebTransport.onDatagramWrite = (bytes) => timeline.push({ event: "datagram", bytes });

  const channel = createChannel({ transport: "webtransport", url: "https://example.test/wt" });
  const received = [];
  let opened = false;
  channel.onClose(() => {});
  channel.onMessage((bytes) => received.push(["stream", [...bytes]]));
  channel.onReliableOrderedMessage((bytes) => received.push(["ordered", [...bytes]]));
  channel.onOpen(() => { opened = true; });
  assert.equal(workers.length, 1);
  assert.equal(channel.connected, false);

  await waitFor(() => opened);
  assert.equal(channel.connected, true);
  const transport = FakeWebTransport.instances.at(-1);
  assert.equal(transport.url, "https://example.test/wt");

  // A reliable datagram the server acknowledges-waits on, then a later stream frame.
  transport.datagramReadable.push(encodeDatagramPacket({ packetSeq: 7, lane: 3, messageID: 0, orderedSeq: 0, payload: new Uint8Array([1]) }));
  await waitFor(() => timeline.some((entry) => entry.event === "datagram" && acknowledges(entry.bytes, 7)));
  transport.streamReadable.push(streamChunk(new Uint8Array([9, 9])));
  await waitFor(() => received.length === 2);
  assert.deepEqual(received, [["ordered", [1]], ["stream", [9, 9]]]);

  const posted = timeline.findIndex((entry) => entry.event === "post" && entry.type === "in");
  const acked = timeline.findIndex((entry) => entry.event === "datagram" && acknowledges(entry.bytes, 7));
  assert.ok(posted >= 0 && posted < acked, "the record is posted to the main thread before its ACK leaves");

  await channel.close();
  assert.equal(workers[0].terminated, true);
  assert.deepEqual(transport.closeInfo, { closeCode: 0, reason: "client disconnect" });
});

test("the worker keeps acknowledging eventual state while the main thread handles nothing", async (t) => {
  const workers = useFakeWorkers(t);
  const channel = createChannel({ transport: "webtransport", url: "https://example.test/wt" });
  let delivered = 0;
  let opened = false;
  channel.onClose(() => {});
  channel.onMessage(() => {});
  channel.onEventualStateMessage(() => { delivered++; });
  channel.onOpen(() => { opened = true; });
  await waitFor(() => opened);
  const transport = FakeWebTransport.instances.at(-1);

  workers[0].freeze();
  for (let seq = 0; seq < 10; seq++) {
    transport.datagramReadable.push(encodeDatagramPacket({ packetSeq: seq, lane: 4, stateToken: BigInt(seq + 1), payload: new Uint8Array([seq]) }));
    await delay(20);
  }
  await waitFor(() => transport.datagramWrites.some((bytes) => isAckOnly(bytes) && acknowledges(bytes, 9)));
  assert.equal(delivered, 0, "the main thread received nothing while frozen");

  workers[0].thaw();
  await waitFor(() => delivered === 10);
  await channel.close();
});

test("the worker proxy keeps the synchronous channel contract", async (t) => {
  useFakeWorkers(t);
  const channel = createChannel({ transport: "webtransport", url: "https://example.test/wt" });
  let opened = false;
  const order = [];
  channel.onClose(() => order.push("close"));
  channel.onMessage(() => {});
  channel.onOpen(() => { opened = true; });

  assert.equal(channel.maxMessageBytes, 256 * 1024);
  assert.equal(channel.unreliable.maxDatagramBytes, 1178);
  assert.equal(channel.reliableUnordered.maxDatagramBytes, 1176);
  assert.equal(channel.reliableOrdered.maxDatagramBytes, 1174);
  assert.throws(
    () => channel.unreliable.send(new Uint8Array(1179)),
    { message: "golem-js: datagram size 1179 exceeds max webtransport datagram payload 1178" },
  );
  assert.throws(
    () => channel.reliableOrdered.send(new Uint8Array(1175)),
    { message: "golem-js: reliable datagram size 1175 exceeds max 1174" },
  );
  channel.send(new Uint8Array([1])); // before open: dropped, as in-thread
  assert.equal(channel.connected, false);

  await waitFor(() => opened);
  const transport = FakeWebTransport.instances.at(-1);
  assert.equal(transport.streamWrites.length, 0);
  assert.throws(
    () => channel.send(new Uint8Array(256 * 1024 + 1)),
    { message: "golem-js: reliable message size 262145 exceeds max reliable message 262144" },
  );
  channel.send(new Uint8Array([4, 2]));
  channel.reliableUnordered.send(new Uint8Array([5]));
  await waitFor(() => transport.streamWrites.length === 1 && transport.datagramWrites.some((bytes) => bytes[21] === 2));
  assert.deepEqual([...transport.streamWrites[0]], [0, 0, 0, 2, 4, 2]);

  const closing = channel.close();
  assert.equal(channel.connected, false);
  channel.send(new Uint8Array([1])); // after close: dropped
  await closing;
});

test("a server close keeps its code, reason and clean flag through the worker", async (t) => {
  useFakeWorkers(t);
  const client = minimalClient();
  const states = [];
  client.subscribeConnectionState((state) => states.push(state));
  client.connect({ candidates: [{ transport: "webtransport", url: "https://example.test/api/wt" }] });
  await waitFor(() => client.connectionState.type === "connected");

  FakeWebTransport.instances.at(-1).close({ closeCode: 4001, reason: "auth_revoked" });
  await waitFor(() => client.connectionState.type === "disconnected");
  const { info } = client.connectionState;
  assert.equal(info.wasClean, true);
  assert.equal(info.code, 4001);
  assert.equal(info.reason, "auth_revoked");
  await waitFor(() => FakeWorker.instances.every((worker) => worker.terminated));
});

test("a 401 before open stays terminal through the worker and a generic failure falls back to WebSocket", async (t) => {
  useFakeWorkers(t, { WebTransport: UnauthorizedWebTransport });
  const rejected = minimalClient();
  rejected.connect(fallbackPlan());
  await waitFor(() => rejected.connectionState.type === "disconnected");
  assert.equal(rejected.connectionState.info.reason, "realtime authorization or revision rejected");
  assert.equal(FakeWebSocket.instances.length, 0);

  globalThis.WebTransport = RejectingWebTransport;
  const fallback = minimalClient();
  fallback.connect(fallbackPlan());
  await waitFor(() => FakeWebSocket.instances.length === 1);
  assert.equal(FakeWebSocket.instances[0].url, "wss://example.test/api/ws");
  fallback.disconnect();
  FakeWebSocket.instances.length = 0;
});

test("a worker that fails to load falls back to the main thread once, without a second dial", async (t) => {
  withGlobals(t, { WebTransport: FakeWebTransport, WebSocket: FakeWebSocket });
  const warnings = [];
  t.mock.method(console, "warn", (message) => warnings.push(message));
  let created = 0;
  let failing;
  configureTransportWorker({
    createWorker: () => {
      created++;
      failing = new FakeWorker({ host: false });
      return failing;
    },
  });
  const before = FakeWebTransport.instances.length;
  const channel = createChannel({ transport: "webtransport", url: "https://example.test/wt" });
  let opened = false;
  channel.onClose(() => {});
  channel.onMessage(() => {});
  channel.onOpen(() => { opened = true; });
  failing.fail();
  await waitFor(() => opened);
  assert.equal(FakeWebTransport.instances.length - before, 1, "exactly one WebTransport session");
  assert.equal(channel.connected, true);
  assert.equal(failing.terminated, true);
  assert.equal(warnings.filter((w) => w.includes("webtransport worker unavailable")).length, 1);

  const second = createChannel({ transport: "webtransport", url: "https://example.test/wt" });
  assert.equal(created, 1, "the unavailable decision sticks for later channels");
  await channel.close();
  await second.close();
});

test("a worker without WebTransport makes the proxy dial on the main thread", async (t) => {
  withGlobals(t, { WebTransport: FakeWebTransport });
  t.mock.method(console, "warn", () => {});
  configureTransportWorker({
    createWorker: () => new FakeWorker({
      host: false,
      stubHost: (message, reply) => {
        if (message.type === "connect") reply({ type: "unsupported" });
      },
    }),
  });
  const before = FakeWebTransport.instances.length;
  const channel = createChannel({ transport: "webtransport", url: "https://example.test/wt" });
  let opened = false;
  channel.onClose(() => {});
  channel.onMessage(() => {});
  channel.onOpen(() => { opened = true; });
  await waitFor(() => opened);
  assert.equal(FakeWebTransport.instances.length - before, 1);
  await channel.close();
});

test("a worker crash after open closes the channel uncleanly and terminates it", async (t) => {
  const workers = useFakeWorkers(t);
  const channel = createChannel({ transport: "webtransport", url: "https://example.test/wt" });
  let opened = false;
  let closed;
  channel.onClose((info) => { closed = info; });
  channel.onMessage(() => {});
  channel.onOpen(() => { opened = true; });
  await waitFor(() => opened);
  t.mock.method(console, "error", () => {});
  workers[0].fail();
  assert.equal(closed.wasClean, false);
  assert.equal(closed.error.message, "golem-js: webtransport worker failed");
  assert.equal(channel.connected, false);
  await waitFor(() => workers[0].terminated);
});

test("the worker closes the session when the main thread stops consuming its backlog", async (t) => {
  const workers = useFakeWorkers(t);
  const channel = createChannel({ transport: "webtransport", url: "https://example.test/wt" });
  let opened = false;
  let closed;
  channel.onClose((info) => { closed = info; });
  channel.onMessage(() => {});
  channel.onOpen(() => { opened = true; });
  await waitFor(() => opened);
  const transport = FakeWebTransport.instances.at(-1);

  workers[0].freeze();
  const frame = streamChunk(new Uint8Array(256 * 1024));
  for (let i = 0; i < 132; i++) transport.streamReadable.push(frame);
  await waitFor(() => workers[0].held.some((message) => message.type === "closed"), 5000);
  workers[0].thaw();
  assert.equal(closed.wasClean, false);
  assert.equal(closed.error.message, "golem-js: webtransport client backlog exceeded");
  await waitFor(() => workers[0].terminated);
});

test("configureTransportWorker({ enabled: false }) keeps WebTransport on the main thread", async (t) => {
  withGlobals(t, { WebTransport: FakeWebTransport });
  let created = 0;
  configureTransportWorker({ enabled: false, createWorker: () => { created++; return new FakeWorker(); } });
  const channel = createChannel({ transport: "webtransport", url: "https://example.test/wt" });
  assert.equal(created, 0);
  await channel.close();
});

test("importing the package or constructing a client never creates a worker; a dial creates the module worker", async (t) => {
  const constructed = [];
  class CountingWorker {
    constructor(url, options) {
      constructed.push({ url: String(url), options });
    }
    postMessage() {}
    terminate() {}
    addEventListener() {}
  }
  withGlobals(t, { Worker: CountingWorker, WebTransport: FakeWebTransport, WebSocket: FakeWebSocket });
  const fresh = await import("../dist/index.js?transport-worker-import");
  minimalClient();
  fresh.createChannel({ transport: "websocket", url: "wss://example.test" }).close?.();
  assert.equal(constructed.length, 0);

  const channel = fresh.createChannel({ transport: "webtransport", url: "https://example.test/wt" });
  assert.equal(constructed.length, 1);
  assert.match(constructed[0].url, /\/dist\/transport_worker\.js$/);
  assert.deepEqual(constructed[0].options, { type: "module" });
  await channel.close();
});
