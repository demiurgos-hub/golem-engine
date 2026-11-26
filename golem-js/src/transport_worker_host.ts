// Runs one WebTransportReliableChannel inside a dedicated worker and relays it
// to the main-thread WorkerWebTransportChannel. Datagram reads, ACKs, resends
// and the protocol timers live here, so a busy main thread no longer delays
// acknowledgements and the server keeps the session.
import type { DisconnectInfo } from "./client.js";
import { sanitizedTransportError, toWireDisconnect } from "./transport_errors.js";
import {
  handlerEventualState,
  handlerReliableOrdered,
  handlerReliableUnordered,
  handlerUnreliable,
  inboundEventualState,
  inboundReliableOrdered,
  inboundReliableUnordered,
  inboundStream,
  inboundUnreliable,
  transportWorkerAliveIntervalMs,
  transportWorkerBacklogBytes,
  type InboundKind,
  type MainToWorkerMessage,
  type TransportWorkerPort,
} from "./transport_worker_protocol.js";
import { WebTransportReliableChannel } from "./webtransport_channel.js";

const scheduleMicrotask =
  typeof queueMicrotask === "function"
    ? queueMicrotask
    : (fn: () => void) => Promise.resolve().then(fn);

/** Own a transferable buffer that holds exactly these bytes. */
function ownedBuffer(bytes: Uint8Array): ArrayBuffer {
  if (
    bytes.byteOffset === 0 &&
    bytes.byteLength === bytes.buffer.byteLength &&
    bytes.buffer instanceof ArrayBuffer
  ) {
    return bytes.buffer;
  }
  return bytes.slice().buffer as ArrayBuffer;
}

/** Serve the transport worker protocol on a port (the worker scope, or a MessageChannel end in tests). */
export function runTransportWorkerHost(port: TransportWorkerPort): void {
  let channel: WebTransportReliableChannel | undefined;
  let connectSeen = false;
  let registered = 0;
  let pending: [InboundKind, Uint8Array][] = [];
  let flushScheduled = false;
  let outstandingBytes = 0;
  let closedPosted = false;
  let closeRequested = false;
  let alive: ReturnType<typeof setInterval> | undefined = setInterval(
    () => port.postMessage({ type: "alive" }),
    transportWorkerAliveIntervalMs,
  );
  (alive as { unref?: () => void }).unref?.();

  const stopAlive = () => {
    if (alive !== undefined) {
      clearInterval(alive);
      alive = undefined;
    }
  };

  // Posts every queued record. Also runs before any packet or stream frame that
  // can carry an ACK is built, so an acknowledged record is always queued for
  // the main thread ahead of anything the server sends after seeing the ACK.
  const flush = () => {
    flushScheduled = false;
    if (pending.length === 0) {
      return;
    }
    const records = pending;
    pending = [];
    const batch: [InboundKind, ArrayBuffer][] = [];
    const transfer: ArrayBuffer[] = [];
    let bytes = 0;
    for (const [kind, record] of records) {
      const buffer = ownedBuffer(record);
      batch.push([kind, buffer]);
      transfer.push(buffer);
      bytes += buffer.byteLength;
    }
    outstandingBytes += bytes;
    port.postMessage({ type: "in", batch }, transfer);
    if (outstandingBytes > transportWorkerBacklogBytes && !closedPosted) {
      postClosed({
        wasClean: false,
        error: sanitizedTransportError("webtransport client backlog exceeded"),
      });
      void channel?.close();
    }
  };

  const enqueue = (kind: InboundKind, bytes: Uint8Array) => {
    if (closedPosted || closeRequested) {
      return;
    }
    pending.push([kind, bytes]);
    if (!flushScheduled) {
      flushScheduled = true;
      scheduleMicrotask(flush);
    }
  };

  const postClosed = (info: DisconnectInfo) => {
    if (closedPosted) {
      return;
    }
    flush();
    closedPosted = true;
    port.postMessage({ type: "closed", info: toWireDisconnect(info) });
  };

  const registerHandlers = (mask: number) => {
    if (!channel) {
      return;
    }
    const added = mask & ~registered;
    registered |= mask;
    // The unreliable handler also receives raw framed-batch datagrams, so it is
    // registered only when the main thread has one, exactly as in-thread.
    if (added & handlerUnreliable) {
      channel.onUnreliableStateMessage((bytes) => enqueue(inboundUnreliable, bytes));
    }
    if (added & handlerReliableUnordered) {
      channel.onReliableUnorderedMessage((bytes) => enqueue(inboundReliableUnordered, bytes));
    }
    if (added & handlerReliableOrdered) {
      channel.onReliableOrderedMessage((bytes) => enqueue(inboundReliableOrdered, bytes));
    }
    if (added & handlerEventualState) {
      channel.onEventualStateMessage((bytes) => enqueue(inboundEventualState, bytes));
    }
  };

  const handle = (message: MainToWorkerMessage) => {
    switch (message.type) {
      case "connect": {
        if (connectSeen || closeRequested) {
          return;
        }
        connectSeen = true;
        if (typeof globalThis.WebTransport !== "function") {
          port.postMessage({ type: "unsupported" });
          return;
        }
        try {
          channel = new WebTransportReliableChannel(
            {
              url: message.url,
              serverCertificateHashes: message.serverCertificateHashes,
              eventualAckIntervalMs: message.eventualAckIntervalMs,
            },
            message.logFailures,
            { beforeAck: flush },
          );
        } catch (error) {
          // The channel already sanitized the failure; its HTTP status survives the wire form.
          postClosed({ wasClean: false, error });
          return;
        }
        channel.onClose((info) => postClosed(info));
        channel.onMessage((bytes) => enqueue(inboundStream, bytes));
        registerHandlers(message.handlers);
        channel.onOpen(() => {
          flush();
          if (!closedPosted && !closeRequested) {
            port.postMessage({ type: "open" });
          }
        });
        return;
      }
      case "handlers":
        registerHandlers(message.handlers);
        return;
      case "send":
        if (channel && !closeRequested) {
          try {
            channel.send(new Uint8Array(message.bytes));
          } catch {
            // The main thread validates sizes before posting.
          }
        }
        return;
      case "lane": {
        const lane = message.lane === 1
          ? channel?.unreliable
          : message.lane === 2
            ? channel?.reliableUnordered
            : channel?.reliableOrdered;
        if (lane && !closeRequested) {
          try {
            lane.send(new Uint8Array(message.bytes));
          } catch {
            // The main thread validates lane budgets before posting.
          }
        }
        return;
      }
      case "credit":
        outstandingBytes = Math.max(0, outstandingBytes - message.bytes);
        return;
      case "close": {
        if (closeRequested) {
          return;
        }
        closeRequested = true;
        pending = [];
        const closing = channel ? channel.close() : Promise.resolve();
        void closing.then(
          () => {
            stopAlive();
            port.postMessage({ type: "closeDone" });
          },
          () => {
            stopAlive();
            port.postMessage({ type: "closeDone" });
          },
        );
        return;
      }
    }
  };

  port.addEventListener("message", (event) => handle(event.data as MainToWorkerMessage));
  port.postMessage({ type: "hello" });
}
