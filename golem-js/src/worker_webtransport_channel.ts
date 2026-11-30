// Main-thread side of the transport worker. WorkerWebTransportChannel keeps the
// synchronous ReliableMessageChannel contract GameClient relies on (connected,
// lane budgets and size errors, callback order) while the WebTransport session,
// datagram ACKs and resends run in a dedicated worker.
import type {
  DisconnectInfo,
  ReliableMessageChannel,
  WebTransportConnectOptions,
} from "./client.js";
import { normalizeCertificateHash } from "./certificate_hash.js";
import {
  fromWireDisconnect,
  logDisconnect,
  sanitizeDisconnectInfo,
  sanitizedTransportError,
} from "./transport_errors.js";
import { assertReliableMessageSize, maxReliableMessageBytes } from "./transport_framing.js";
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
  transportWorkerCloseTimeoutMs,
  transportWorkerCreditBytes,
  transportWorkerWatchdogMs,
  type InboundKind,
  type MainToWorkerMessage,
  type WorkerToMainMessage,
} from "./transport_worker_protocol.js";
import {
  DatagramLaneAdapter,
  WebTransportReliableChannel,
  assertLanePayload,
  datagramLaneReliableOrdered,
  datagramLaneReliableUnordered,
  datagramLaneUnreliable,
  maxLanePayloadBytes,
  type DatagramLane,
} from "./webtransport_channel.js";

/** The subset of the browser Worker API the transport uses. */
export interface TransportWorkerLike {
  postMessage(message: unknown, transfer?: Transferable[]): void;
  terminate(): void;
  addEventListener(type: "message" | "error" | "messageerror", listener: (event: any) => void): void;
}

/** Process-wide transport worker settings. */
export interface TransportWorkerConfig {
  /** False runs WebTransport on the main thread, as before this option existed. Defaults to true. */
  enabled?: boolean;
  /**
   * Build the worker yourself, for bundlers that do not emit
   * `new Worker(new URL("./transport_worker.js", import.meta.url), { type: "module" })`
   * from dependencies. The worker must run golem-engine's `transport_worker.js`.
   */
  createWorker?: () => TransportWorkerLike;
}

let workerConfig: TransportWorkerConfig = {};
let workerUnavailable = false;

/**
 * Configure where built-in WebTransport channels run. By default each channel
 * runs in its own dedicated module worker, so datagram acknowledgements keep
 * flowing while the page is busy rendering. Calling this replaces the previous
 * settings and clears an earlier "worker unavailable" decision; call it with no
 * argument to restore the defaults. Existing connections are unaffected.
 */
export function configureTransportWorker(config: TransportWorkerConfig = {}): void {
  workerConfig = { ...config };
  workerUnavailable = false;
}

function markWorkerUnavailable(reason: string): void {
  if (workerUnavailable) {
    return;
  }
  workerUnavailable = true;
  console.warn(`golem-js: webtransport worker unavailable (${reason}); using the main-thread transport`);
}

/** A worker for one new WebTransport channel, or undefined to run it on the main thread. */
export function spawnTransportWorker(): TransportWorkerLike | undefined {
  if (workerConfig.enabled === false || workerUnavailable) {
    return undefined;
  }
  try {
    if (workerConfig.createWorker) {
      return workerConfig.createWorker();
    }
    if (typeof Worker !== "function") {
      return undefined;
    }
    // Keep this exact form: bundlers recognize it and emit the worker module.
    return new Worker(new URL("./transport_worker.js", import.meta.url), { type: "module" }) as TransportWorkerLike;
  } catch {
    markWorkerUnavailable("worker could not be created");
    return undefined;
  }
}

/** Mirror the synchronous checks of `new WebTransport()` so setup failures still throw from createChannel. */
function validatedWorkerOptions(options: WebTransportConnectOptions): WebTransportConnectOptions & {
  serverCertificateHashes?: { algorithm: string; value: ArrayBuffer }[];
} {
  const serverCertificateHashes = options.serverCertificateHashes?.map(normalizeCertificateHash);
  try {
    const parsed = new URL(options.url);
    if (parsed.protocol !== "https:" || parsed.hash !== "") {
      throw new SyntaxError("WebTransport requires an https URL without a fragment");
    }
  } catch (error) {
    throw sanitizedTransportError("webtransport connection setup failed", error);
  }
  return {
    url: options.url,
    serverCertificateHashes,
    eventualAckIntervalMs: options.eventualAckIntervalMs,
  };
}

/** ReliableMessageChannel whose WebTransport session runs in a dedicated worker. */
export class WorkerWebTransportChannel implements ReliableMessageChannel {
  readonly maxMessageBytes = maxReliableMessageBytes;
  readonly unreliable = new DatagramLaneAdapter(
    maxLanePayloadBytes(datagramLaneUnreliable),
    (bytes) => this._sendLane(datagramLaneUnreliable, bytes),
  );
  readonly reliableUnordered = new DatagramLaneAdapter(
    maxLanePayloadBytes(datagramLaneReliableUnordered),
    (bytes) => this._sendLane(datagramLaneReliableUnordered, bytes),
  );
  readonly reliableOrdered = new DatagramLaneAdapter(
    maxLanePayloadBytes(datagramLaneReliableOrdered),
    (bytes) => this._sendLane(datagramLaneReliableOrdered, bytes),
  );
  private _worker?: TransportWorkerLike;
  private _delegate?: WebTransportReliableChannel;
  private readonly _options: WebTransportConnectOptions & {
    serverCertificateHashes?: { algorithm: string; value: ArrayBuffer }[];
  };
  private readonly _logFailures: boolean;
  private _started = false;
  private _hello = false;
  private _open = false;
  private _closeNotified = false;
  private _closing?: Promise<void>;
  private _workerShutdown?: Promise<void>;
  private _finishShutdown?: () => void;
  private _handlers = 0;
  private _consumedBytes = 0;
  private _lastWorkerMessageAt = 0;
  private _lastWatchdogTick = 0;
  private _watchdog?: ReturnType<typeof setInterval>;
  private _onOpen?: () => void;
  private _onMessage?: (bytes: Uint8Array) => void;
  private _onUnreliable?: (bytes: Uint8Array) => void;
  private _onReliableUnordered?: (bytes: Uint8Array) => void;
  private _onReliableOrdered?: (bytes: Uint8Array) => void;
  private _onEventualState?: (bytes: Uint8Array) => void;
  private _onClose?: (info: DisconnectInfo) => void;

  constructor(worker: TransportWorkerLike, options: WebTransportConnectOptions, logFailures = true) {
    try {
      this._options = validatedWorkerOptions(options);
    } catch (error) {
      try {
        worker.terminate();
      } catch {
        // The setup failure below is what the caller needs.
      }
      throw error;
    }
    this._logFailures = logFailures;
    this._worker = worker;
    worker.addEventListener("message", (event) => this._handleWorkerMessage(event.data as WorkerToMainMessage));
    worker.addEventListener("error", () => this._handleWorkerError());
    worker.addEventListener("messageerror", () => this._handleWorkerError());
    // GameClient registers its callbacks right after construction; connecting a
    // microtask later sends them with the dial.
    queueMicrotask(() => this._start());
  }

  get connected(): boolean {
    if (this._delegate) {
      return this._delegate.connected;
    }
    return this._open && !this._closeNotified && this._closing === undefined;
  }

  close(): Promise<void> {
    if (this._closing) {
      return this._closing;
    }
    if (this._delegate) {
      this._closing = this._delegate.close();
      return this._closing;
    }
    this._open = false;
    this._closing = this._shutdownWorker();
    return this._closing;
  }

  send(bytes: Uint8Array): void {
    if (this._delegate) {
      this._delegate.send(bytes);
      return;
    }
    if (!this._open || this._closeNotified || this._closing) {
      return;
    }
    assertReliableMessageSize(bytes.byteLength);
    const copy = bytes.slice();
    this._post({ type: "send", bytes: copy.buffer }, [copy.buffer]);
  }

  onOpen(fn: () => void): void { this._onOpen = fn; }
  onMessage(fn: (bytes: Uint8Array) => void): void { this._onMessage = fn; }
  onUnreliableStateMessage(fn: (bytes: Uint8Array) => void): void {
    this._onUnreliable = fn;
    this._addHandler(handlerUnreliable);
  }
  onReliableUnorderedMessage(fn: (bytes: Uint8Array) => void): void {
    this._onReliableUnordered = fn;
    this._addHandler(handlerReliableUnordered);
  }
  onReliableOrderedMessage(fn: (bytes: Uint8Array) => void): void {
    this._onReliableOrdered = fn;
    this._addHandler(handlerReliableOrdered);
  }
  onEventualStateMessage(fn: (bytes: Uint8Array) => void): void {
    this._onEventualState = fn;
    this._addHandler(handlerEventualState);
  }
  onClose(fn: (info: DisconnectInfo) => void): void { this._onClose = fn; }

  private _start(): void {
    if (this._started || this._closing || this._delegate || this._closeNotified) {
      return;
    }
    this._started = true;
    this._post({
      type: "connect",
      url: this._options.url,
      serverCertificateHashes: this._options.serverCertificateHashes,
      eventualAckIntervalMs: this._options.eventualAckIntervalMs,
      logFailures: this._logFailures,
      handlers: this._handlers,
    });
  }

  private _addHandler(bit: number): void {
    if (this._handlers & bit) {
      return;
    }
    this._handlers |= bit;
    if (this._delegate) {
      this._registerDelegateHandlers(this._delegate, bit);
    } else if (this._started && !this._closing) {
      this._post({ type: "handlers", handlers: this._handlers });
    }
  }

  private _sendLane(lane: DatagramLane, bytes: Uint8Array): void {
    if (this._delegate) {
      const target = lane === datagramLaneUnreliable
        ? this._delegate.unreliable
        : lane === datagramLaneReliableOrdered
          ? this._delegate.reliableOrdered
          : this._delegate.reliableUnordered;
      target?.send(bytes);
      return;
    }
    assertLanePayload(lane, bytes);
    if (this._closeNotified || this._closing) {
      return;
    }
    const copy = bytes.slice();
    this._post({ type: "lane", lane: lane as 1 | 2 | 3, bytes: copy.buffer }, [copy.buffer]);
  }

  private _handleWorkerMessage(message: WorkerToMainMessage): void {
    this._lastWorkerMessageAt = Date.now();
    switch (message.type) {
      case "hello":
        this._hello = true;
        this._startWatchdog();
        return;
      case "unsupported":
        this._fallBackToMainThread("WebTransport is not available in workers");
        return;
      case "open":
        if (this._closing || this._closeNotified || this._delegate) {
          return;
        }
        this._open = true;
        this._onOpen?.();
        return;
      case "in":
        this._dispatch(message.batch);
        return;
      case "closed":
        this._open = false;
        // The worker channel already sanitized and logged this close.
        this._emitClose(fromWireDisconnect(message.info), false);
        void this._shutdownWorker();
        return;
      case "closeDone":
        this._finishShutdown?.();
        return;
      case "alive":
        return;
    }
  }

  private _dispatch(batch: [InboundKind, ArrayBuffer][]): void {
    for (const [kind, buffer] of batch) {
      this._credit(buffer.byteLength);
      if (this._closing || this._closeNotified || this._delegate) {
        continue;
      }
      const handler = kind === inboundStream
        ? this._onMessage
        : kind === inboundUnreliable
          ? this._onUnreliable
          : kind === inboundReliableUnordered
            ? this._onReliableUnordered
            : kind === inboundReliableOrdered
              ? this._onReliableOrdered
              : kind === inboundEventualState
                ? this._onEventualState
                : undefined;
      try {
        handler?.(new Uint8Array(buffer));
      } catch {
        this._failLocally(kind === inboundStream ? "webtransport stream read failed" : "webtransport datagram read failed");
      }
    }
  }

  private _credit(bytes: number): void {
    this._consumedBytes += bytes;
    if (this._consumedBytes >= transportWorkerCreditBytes) {
      const credit = this._consumedBytes;
      this._consumedBytes = 0;
      this._post({ type: "credit", bytes: credit });
    }
  }

  private _handleWorkerError(): void {
    if (this._delegate || this._closeNotified || !this._worker) {
      return;
    }
    if (!this._hello) {
      // The worker never ran: nothing was dialed and the credentials are unused.
      this._fallBackToMainThread("worker failed to load");
      return;
    }
    this._failLocally("webtransport worker failed");
  }

  private _fallBackToMainThread(reason: string): void {
    if (this._closing || this._closeNotified || this._delegate) {
      return;
    }
    markWorkerUnavailable(reason);
    this._terminateWorker();
    let delegate: WebTransportReliableChannel;
    try {
      delegate = new WebTransportReliableChannel(this._options, this._logFailures);
    } catch (error) {
      this._emitClose({ wasClean: false, error }, true);
      return;
    }
    this._delegate = delegate;
    delegate.onClose((info) => this._emitClose(info, false));
    delegate.onMessage((bytes) => this._onMessage?.(bytes));
    this._registerDelegateHandlers(delegate, this._handlers);
    delegate.onOpen(() => this._onOpen?.());
  }

  private _registerDelegateHandlers(delegate: WebTransportReliableChannel, mask: number): void {
    if (mask & handlerUnreliable) {
      delegate.onUnreliableStateMessage((bytes) => this._onUnreliable?.(bytes));
    }
    if (mask & handlerReliableUnordered) {
      delegate.onReliableUnorderedMessage((bytes) => this._onReliableUnordered?.(bytes));
    }
    if (mask & handlerReliableOrdered) {
      delegate.onReliableOrderedMessage((bytes) => this._onReliableOrdered?.(bytes));
    }
    if (mask & handlerEventualState) {
      delegate.onEventualStateMessage((bytes) => this._onEventualState?.(bytes));
    }
  }

  /** Close after a failure detected on the main thread and stop the worker. */
  private _failLocally(message: string): void {
    this._open = false;
    this._emitClose({ wasClean: false, error: sanitizedTransportError(message) }, true);
    void this._shutdownWorker();
  }

  private _emitClose(info: DisconnectInfo, log: boolean): void {
    if (this._closeNotified) {
      return;
    }
    this._closeNotified = true;
    this._open = false;
    const safeInfo = sanitizeDisconnectInfo("webtransport", info);
    if (log && this._logFailures) {
      logDisconnect("webtransport", safeInfo);
    }
    this._onClose?.(safeInfo);
  }

  private _post(message: MainToWorkerMessage, transfer?: Transferable[]): void {
    const worker = this._worker;
    if (!worker) {
      return;
    }
    try {
      worker.postMessage(message, transfer ?? []);
    } catch {
      if (message.type !== "close") {
        this._failLocally("webtransport worker failed");
      }
    }
  }

  /** Ask the worker to close gracefully (bounded), then terminate it. */
  private _shutdownWorker(): Promise<void> {
    if (this._workerShutdown) {
      return this._workerShutdown;
    }
    this._stopWatchdog();
    if (!this._worker) {
      this._workerShutdown = Promise.resolve();
      return this._workerShutdown;
    }
    this._workerShutdown = new Promise<void>((resolve) => {
      const timer = setTimeout(() => this._finishShutdown?.(), transportWorkerCloseTimeoutMs);
      this._finishShutdown = () => {
        this._finishShutdown = undefined;
        clearTimeout(timer);
        this._terminateWorker();
        resolve();
      };
    });
    const worker = this._worker;
    try {
      worker.postMessage({ type: "close" } satisfies MainToWorkerMessage);
    } catch {
      this._finishShutdown?.();
    }
    return this._workerShutdown;
  }

  private _terminateWorker(): void {
    this._stopWatchdog();
    const worker = this._worker;
    if (!worker) {
      return;
    }
    this._worker = undefined;
    try {
      worker.terminate();
    } catch {
      // Already gone.
    }
  }

  private _startWatchdog(): void {
    if (this._watchdog !== undefined) {
      return;
    }
    this._lastWatchdogTick = Date.now();
    this._watchdog = setInterval(() => this._checkWorker(), transportWorkerAliveIntervalMs);
    (this._watchdog as { unref?: () => void }).unref?.();
  }

  private _stopWatchdog(): void {
    if (this._watchdog !== undefined) {
      clearInterval(this._watchdog);
      this._watchdog = undefined;
    }
  }

  private _checkWorker(): void {
    const now = Date.now();
    const lag = now - this._lastWatchdogTick;
    this._lastWatchdogTick = now;
    // After a main-thread stall the worker's queued messages have not been
    // handled yet; judge it on the next tick instead.
    if (lag > 2 * transportWorkerAliveIntervalMs) {
      return;
    }
    if (now - this._lastWorkerMessageAt > transportWorkerWatchdogMs) {
      this._failLocally("webtransport worker stopped responding");
    }
  }
}
