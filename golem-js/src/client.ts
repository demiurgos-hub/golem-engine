import { cloneCertificateHash } from "./certificate_hash.js";
import { classifyAckInterval, isAllowedFallbackPair } from "./realtime_policy.js";
import { redactURL } from "./credential_sanitization.js";
import { PbReader } from "./codec.js";
import { ServerTickClock } from "./server_clock.js";
import {
  clientCloseControlFrame,
  decodeReliableBatchPayload,
  maxReliableMessageBytes,
} from "./transport_framing.js";
import {
  isTerminalPreOpenFailure,
  logDisconnect,
  sanitizeDisconnectInfo,
  sanitizedTransportError,
} from "./transport_errors.js";
import { WebTransportReliableChannel } from "./webtransport_channel.js";
import { WorkerWebTransportChannel, spawnTransportWorker } from "./worker_webtransport_channel.js";

const maxWebSocketPayloadBytes = maxReliableMessageBytes;
const clientSpaceAckControlFrame = new Uint8Array([0x00, 0x4f, 0x47, 0x53, 0x03]);
const clientSpaceAckControlBytes = clientSpaceAckControlFrame.byteLength + 8;
const clientEntityResyncControlFrame = new Uint8Array([0x00, 0x4f, 0x47, 0x53, 0x04]);
const clientEntityResyncControlBytes = clientEntityResyncControlFrame.byteLength + 8;
// Compact datagram batches held while a space transition is open. Built-in
// datagrams are at most 1200 bytes, so the batch count normally binds first.
const maxHeldSpaceTransitionBatches = 1024;
const maxHeldSpaceTransitionBytes = 4 * 1024 * 1024;
const webTransportEstablishmentTimeoutMs = 5000;
const suppressTransportLogs = Symbol("golem-js.suppressTransportLogs");

const eventRecordTag = 0;

const scheduleMicrotask =
  typeof queueMicrotask === "function"
    ? queueMicrotask
    : (fn: () => void) => Promise.resolve().then(fn);

function varintSize(v: number): number {
  let size = 1;
  while (v > 0x7f) {
    v >>>= 7;
    size++;
  }
  return size;
}

function clientPacketEntrySize(frame: Uint8Array): number {
  return 1 + varintSize(frame.byteLength) + frame.byteLength;
}

/**
 * Contract that generated EntityManagers satisfy.
 * GameClient calls applyUpdate for every decoded binary frame.
 */
export interface EntityManagerLike {
  applyUpdate(update: unknown): void;
  applyCompactUpdate?(frame: Uint8Array): void;
  applyTimedUpdate?(update: unknown, batch: number): void;
  applyTimedCompactUpdate?(frame: Uint8Array, batch: number, sample: number): void;
  get(entityId: number): unknown;
  /** Optional: drop all entities (fires remove listeners). Called on disconnect. */
  clear?(): void;
  /**
   * Optional: register a listener fired with an entity id when the compact
   * records held for an entity whose spawn has not arrived are evicted. Those
   * datagrams were already acknowledged, so GameClient registers a listener
   * that asks the server for a full state of the entity. Generated
   * EntityManagers implement it.
   */
  onResyncNeeded?(fn: (entityId: number) => void): () => void;
}

/**
 * Contract that generated WorldManagers satisfy.
 * GameClient calls applyUpdate for every decoded world data frame.
 */
export interface WorldManagerLike {
  applyUpdate(update: unknown): void;
  /**
   * Optional: drop the world data of the named world type when the server
   * sends WorldCleared, for example after a move into a space that does not
   * define it. Generated WorldManagers implement it; without it the message
   * is ignored.
   */
  clearWorld?(name: string): void;
}

/**
 * Contract that the generated EventManager satisfies.
 * GameClient calls applyRaw for every received server event frame.
 */
export interface EventManagerLike {
  applyRaw(bytes: Uint8Array): void;
}

/**
 * Optional lifecycle hooks that entity subclasses may implement.
 * The EntityManager calls these automatically when present.
 */
export interface EntityLifecycle {
  onSpawn?(): void;
  onRemove?(): void;
}

/** Parsed ServerMessage envelope fields. */
export interface ServerMessage {
  entityUpdate?: Uint8Array;
  worldUpdate?: Uint8Array;
  serverEvent?: Uint8Array;
}

/** Normalized connection-close data shared across transports. */
export interface DisconnectInfo {
  code?: number;
  reason?: string;
  wasClean: boolean;
  error?: unknown;
}

/** Current transport state, observable without replacing legacy callbacks. */
export type GameClientConnectionState =
  | { type: "idle" }
  | { type: "connecting" }
  | { type: "connected"; transport: TransportKind }
  | { type: "disconnected"; info: DisconnectInfo };

/** Supported built-in transport kinds for GameClient.connect(). */
export type TransportKind = "websocket" | "webtransport";

/** Browser certificate hash accepted by WebTransport. */
export interface WebTransportCertificateHash {
  algorithm: string;
  value: ArrayBuffer | ArrayBufferView | string;
}

/** Options for the built-in WebTransport adapter. */
export interface WebTransportConnectOptions {
  url: string;
  serverCertificateHashes?: WebTransportCertificateHash[];
  /** Delay before sending standalone eventual-state ACK packets when ACKs are not piggybacked. */
  eventualAckIntervalMs?: number;
}

/** Credential-free realtime endpoint advertised by a Golem server. */
export interface RealtimeEndpoint {
  transport: TransportKind;
  url: string;
  serverCertificateHashes?: WebTransportCertificateHash[];
  /** Delay before sending standalone eventual-state ACK packets when ACKs are not piggybacked. */
  eventualAckIntervalMs?: number;
}

/** Transport-aware connection options for GameClient.connect(). */
export interface ConnectOptions extends RealtimeEndpoint {}

/** Resolves fresh credentials immediately before one physical transport dial. */
export type ConnectOptionsResolver = (
  endpoint: RealtimeEndpoint,
  signal: AbortSignal,
) => ConnectOptions | Promise<ConnectOptions>;

/** Ordered credential-free endpoints for one logical connection attempt. */
export interface ConnectPlan {
  candidates: readonly RealtimeEndpoint[];
  resolveOptions?: ConnectOptionsResolver;
}

/** Every connection input accepted by GameClient.connect(). */
export type ConnectInput = string | ConnectOptions | ConnectPlan;

type InternalConnectOptions = ConnectOptions & {
  [suppressTransportLogs]?: boolean;
};

/** Send-only unreliable lane exposed by transports that support datagrams. */
export interface UnreliableMessageChannel {
  readonly maxDatagramBytes: number;
  send(bytes: Uint8Array): void;
}

/** Send-only reliable unordered datagram lane exposed by transports that support datagrams. */
export interface ReliableUnorderedMessageChannel {
  readonly maxDatagramBytes: number;
  send(bytes: Uint8Array): void;
}

/** Send-only reliable ordered datagram lane exposed by transports that support datagrams. */
export interface ReliableOrderedMessageChannel {
  readonly maxDatagramBytes: number;
  send(bytes: Uint8Array): void;
}

/** Transport-neutral reliable channel used by GameClient. */
export interface ReliableMessageChannel {
  readonly connected: boolean;
  readonly maxMessageBytes: number;
  readonly unreliable?: UnreliableMessageChannel;
  readonly reliableUnordered?: ReliableUnorderedMessageChannel;
  readonly reliableOrdered?: ReliableOrderedMessageChannel;
  close(): void | Promise<void>;
  send(bytes: Uint8Array): void;
  onOpen(fn: () => void): void;
  onMessage(fn: (bytes: Uint8Array) => void): void;
  onUnreliableStateMessage?(fn: (bytes: Uint8Array) => void): void;
  onReliableUnorderedMessage?(fn: (bytes: Uint8Array) => void): void;
  onReliableOrderedMessage?(fn: (bytes: Uint8Array) => void): void;
  onEventualStateMessage?(fn: (bytes: Uint8Array) => void): void;
  onClose(fn: (info: DisconnectInfo) => void): void;
}

/** Configuration accepted by GameClient's constructor. */
export interface GameClientOptions {
  /** Decode a binary EntityUpdate frame from the server. */
  decode: (bytes: Uint8Array) => unknown;
  /** Encode a command object to a ClientMessage binary frame. */
  encode: (cmd: object) => Uint8Array;
  /** Encode one or more ClientMessage frames into a ClientPacket payload. */
  encodePacket: (frames: Uint8Array[]) => Uint8Array;
  /** The generated EntityManager instance. */
  entityManager: EntityManagerLike;
  /** Decode a binary WorldUpdate frame from the server (optional). */
  decodeWorld?: (bytes: Uint8Array) => unknown;
  /** The generated WorldManager instance (optional). */
  worldManager?: WorldManagerLike;
  /** The generated EventManager instance (optional). */
  eventManager?: EventManagerLike;
  /** Build a reliable transport channel for connect(options). */
  createChannel?: (options: ConnectOptions) => ReliableMessageChannel;
  /**
   * Reports whether a custom channel factory can use a transport. When omitted,
   * custom factories are assumed to support both transports and built-in
   * factories check the corresponding browser global.
   */
  supportsTransport?: (transport: TransportKind) => boolean;
  /**
   * Monotonic clock in milliseconds for the server tick estimate. Defaults to
   * `performance.now()`.
   */
  now?: () => number;
}

function isConnectPlan(input: ConnectInput): input is ConnectPlan {
  return typeof input === "object" && input !== null && "candidates" in input;
}

function cloneRealtimeEndpoint(endpoint: RealtimeEndpoint): RealtimeEndpoint {
  return {
    transport: endpoint.transport,
    url: endpoint.url,
    serverCertificateHashes: endpoint.serverCertificateHashes?.map(
      cloneCertificateHash,
    ),
    eventualAckIntervalMs: endpoint.eventualAckIntervalMs,
  };
}

function validateRealtimeEndpoint(
  endpoint: RealtimeEndpoint,
  label: string,
): void {
  if (endpoint == null || typeof endpoint !== "object") {
    throw new Error(`golem-js: ${label} must be an object`);
  }
  if (endpoint.transport !== "websocket" && endpoint.transport !== "webtransport") {
    throw new Error(`golem-js: ${label} has an unsupported transport`);
  }
  if (typeof endpoint.url !== "string" || endpoint.url.trim() === "") {
    throw new Error(`golem-js: ${label} url is required`);
  }
  try {
    new URL(endpoint.url);
  } catch {
    throw new Error(`golem-js: ${label} url is invalid`);
  }
  if (
    endpoint.eventualAckIntervalMs !== undefined &&
    classifyAckInterval(endpoint.eventualAckIntervalMs) !== undefined
  ) {
    throw new Error(`golem-js: ${label} eventualAckIntervalMs is invalid`);
  }
}

function validateConnectionPlan(plan: ConnectPlan): RealtimeEndpoint[] {
  if (!Array.isArray(plan.candidates) || plan.candidates.length === 0) {
    throw new Error("golem-js: connection plan requires at least one candidate");
  }
  if (plan.candidates.length > 2) {
    throw new Error("golem-js: connection plan supports at most two candidates");
  }
  const candidates = plan.candidates.map((candidate, index) => {
    validateRealtimeEndpoint(candidate, `connection plan candidate ${index}`);
    return cloneRealtimeEndpoint(candidate);
  });
  if (
    candidates.length === 2 &&
    !isAllowedFallbackPair(candidates[0].transport, candidates[1].transport)
  ) {
    throw new Error(
      "golem-js: connection plan fallback must be webtransport then websocket",
    );
  }
  if (typeof plan.resolveOptions !== "undefined" && typeof plan.resolveOptions !== "function") {
    throw new Error("golem-js: connection plan resolveOptions must be a function");
  }
  return candidates;
}

function urlWithoutQuery(url: string): string {
  const parsed = new URL(url);
  parsed.search = "";
  return parsed.toString();
}

function resolvedConnectOptions(
  endpoint: RealtimeEndpoint,
  resolved: ConnectOptions,
): ConnectOptions {
  if (resolved == null || typeof resolved !== "object") {
    throw new Error("golem-js: resolved connection options must be an object");
  }
  if (resolved.transport !== endpoint.transport) {
    throw new Error("golem-js: connection options resolver changed transport");
  }
  if (typeof resolved.url !== "string" || resolved.url.trim() === "") {
    throw new Error("golem-js: resolved connection url is required");
  }
  try {
    if (urlWithoutQuery(resolved.url) !== urlWithoutQuery(endpoint.url)) {
      throw new Error("different endpoint");
    }
  } catch {
    throw new Error(
      "golem-js: connection options resolver may only change URL query parameters",
    );
  }
  if (
    resolved.eventualAckIntervalMs !== endpoint.eventualAckIntervalMs ||
    !sameCertificateHashes(
      resolved.serverCertificateHashes,
      endpoint.serverCertificateHashes,
    )
  ) {
    throw new Error(
      "golem-js: connection options resolver changed credential-free endpoint metadata",
    );
  }
  return {
    ...cloneRealtimeEndpoint(endpoint),
    url: resolved.url,
  };
}

function sameCertificateHashes(
  left: readonly WebTransportCertificateHash[] | undefined,
  right: readonly WebTransportCertificateHash[] | undefined,
): boolean {
  const a = left ?? [];
  const b = right ?? [];
  return a.length === b.length && a.every(
    (hash, index) => certificateHashAffinityValue(hash) === certificateHashAffinityValue(b[index]),
  );
}

function certificateHashAffinityValue(
  hash: WebTransportCertificateHash,
): string {
  if (typeof hash.value === "string") {
    return `${hash.algorithm}:${hash.value}`;
  }
  const bytes = ArrayBuffer.isView(hash.value)
    ? new Uint8Array(hash.value.buffer, hash.value.byteOffset, hash.value.byteLength)
    : new Uint8Array(hash.value);
  let value = "";
  for (const byte of bytes) {
    value += byte.toString(16).padStart(2, "0");
  }
  return `${hash.algorithm}:${value}`;
}

function connectionPlanAffinityKey(candidates: readonly RealtimeEndpoint[]): string {
  return JSON.stringify(candidates.map((candidate) => ({
    transport: candidate.transport,
    url: candidate.url,
    serverCertificateHashes: candidate.serverCertificateHashes?.map(
      certificateHashAffinityValue,
    ) ?? [],
    eventualAckIntervalMs: candidate.eventualAckIntervalMs ?? 0,
  })));
}

function builtInSupportsTransport(transport: TransportKind): boolean {
  if (transport === "webtransport") {
    return typeof globalThis.WebTransport === "function";
  }
  return typeof globalThis.WebSocket === "function";
}

/**
 * GameClient owns the active reliable transport channel, feeds decoded updates
 * into the EntityManager, WorldManager, and EventManager, and sends encoded
 * commands to the server.
 */
export class GameClient {
  readonly entities: EntityManagerLike;
  readonly world: WorldManagerLike | undefined;
  readonly events: EventManagerLike | undefined;
  private _channel: ReliableMessageChannel | null = null;
  private _decode: (bytes: Uint8Array) => unknown;
  private _encode: (cmd: object) => Uint8Array;
  private _encodePacket: (frames: Uint8Array[]) => Uint8Array;
  private _decodeWorld?: (bytes: Uint8Array) => unknown;
  private _createChannel: (options: ConnectOptions) => ReliableMessageChannel;
  private _supportsTransport: (transport: TransportKind) => boolean;
  private _onConnect?: () => void;
  private _onDisconnect?: (ev: DisconnectInfo) => void;
  private _connectionState: GameClientConnectionState = { type: "idle" };
  private readonly _connectionStateListeners = new Set<
    (state: GameClientConnectionState) => void
  >();
  private _queuedFrames: Uint8Array[] = [];
  private _queuedBytes = 0;
  private _flushScheduled = false;
  private _connectionGeneration = 0;
  private _connectionOpened = false;
  private _attemptAbort?: AbortController;
  private _attemptTimeout?: ReturnType<typeof setTimeout>;
  private _finalizedGeneration = -1;
  private _planAffinityKey?: string;
  private _stickyWebSocket = false;
  private _space = 0;
  private readonly _spaceChangedListeners = new Set<
    (oldSpace: number, newSpace: number) => void
  >();
  private _spaceTransition?: number;
  /**
   * Latest transition announced on this connection; survives SpaceSettled.
   * Datagram event records of an older transition (untagged ones count as 0)
   * are dropped.
   */
  private _currentTransition = 0;
  private _heldBatches: Uint8Array[] = [];
  private _heldBytes = 0;
  private readonly _serverClock = new ServerTickClock();
  private _streamTick = 0;
  private readonly _now: () => number;

  constructor(options: GameClientOptions) {
    this.entities = options.entityManager;
    this.world = options.worldManager;
    this.events = options.eventManager;
    this._decode = options.decode;
    this._encode = options.encode;
    this._encodePacket = options.encodePacket;
    this._decodeWorld = options.decodeWorld;
    this._createChannel = options.createChannel ?? createChannel;
    this._supportsTransport = options.supportsTransport ?? (
      options.createChannel == null
        ? builtInSupportsTransport
        : () => true
    );
    this._now = options.now ?? (() => performance.now());
    this.entities.onResyncNeeded?.((entityId) => this._requestEntityResync(entityId));
  }

  /**
   * Ask the server for a full state of an entity whose held compact records
   * were evicted. A failed send closes the connection: the entity would
   * otherwise stay without state.
   */
  private _requestEntityResync(entityId: number): void {
    const channel = this._channel;
    if (channel?.connected) {
      try {
        channel.send(encodeEntityResync(entityId));
      } catch {
        this._failConnection("entity resync send failed");
      }
    }
  }

  /** Open a connection using the built-in transport adapter. */
  connect(input: ConnectInput): void {
    if (isConnectPlan(input)) {
      this._connectPlan(input);
      return;
    }

    this._planAffinityKey = undefined;
    this._stickyWebSocket = false;
    const generation = this._beginConnection();
    if (!this._isCurrentGeneration(generation)) {
      return;
    }
    const options: ConnectOptions = typeof input === "string"
      ? { transport: "websocket", url: input }
      : input;
    console.debug(
      `golem-js: connecting transport=${options.transport} url=${redactURL(options.url)}`,
    );
    let channel: ReliableMessageChannel;
    try {
      channel = this._createChannel(options);
    } catch (error) {
      if (this._isCurrentGeneration(generation)) {
        this._setConnectionState({
          type: "disconnected",
          info: {
            wasClean: false,
            reason: `${options.transport} connection setup failed`,
            error: sanitizedTransportError(`${options.transport} connection setup failed`),
          },
        });
      }
      throw error;
    }
    this._channel = channel;
    channel.onClose((ev) => {
      if (!this._isCurrentChannel(generation, channel)) {
        return;
      }
      const safeInfo = sanitizeDisconnectInfo(options.transport, ev);
      this._connectionOpened = false;
      this._clearQueuedFrames();
      this._clearSessionState();
      this._channel = null;
      this._setConnectionState({ type: "disconnected", info: safeInfo });
      if (this._isCurrentGeneration(generation)) this._onDisconnect?.(safeInfo);
    });
    this._bindMessageCallbacks(channel, () => this._isCurrentChannel(generation, channel));
    channel.onOpen(() => {
      if (this._isCurrentChannel(generation, channel)) {
        this._connectionOpened = true;
        this._setConnectionState({ type: "connected", transport: options.transport });
        if (this._isCurrentChannel(generation, channel)) this._onConnect?.();
      }
    });
  }

  /** Close the current connection, if any. */
  disconnect(): void {
    this._beginConnection("idle");
  }

  private _connectPlan(plan: ConnectPlan): void {
    const candidates = validateConnectionPlan(plan);
    const affinityKey = connectionPlanAffinityKey(candidates);
    if (this._planAffinityKey !== affinityKey) {
      this._planAffinityKey = affinityKey;
      this._stickyWebSocket = false;
    }
    const orderedCandidates = this._stickyWebSocket
      ? candidates.filter((candidate) => candidate.transport === "websocket")
      : candidates;
    const generation = this._beginConnection();
    if (!this._isCurrentGeneration(generation)) {
      return;
    }
    this._attemptAbort = new AbortController();
    this._tryPlanCandidate(
      generation,
      affinityKey,
      orderedCandidates,
      plan.resolveOptions,
      0,
    );
  }

  private _tryPlanCandidate(
    generation: number,
    affinityKey: string,
    candidates: RealtimeEndpoint[],
    resolver: ConnectOptionsResolver | undefined,
    index: number,
    attempted = false,
  ): void {
    if (!this._isCurrentGeneration(generation)) {
      return;
    }
    if (index >= candidates.length) {
      this._finishPlanFailure(
        generation,
        candidates[candidates.length - 1]?.transport ?? "websocket",
        attempted
          ? "all realtime transport candidates failed"
          : "no supported realtime transport is available",
      );
      return;
    }

    const endpoint = candidates[index];
    let supported: boolean;
    try {
      supported = this._supportsTransport(endpoint.transport);
    } catch {
      this._finishPlanFailure(
        generation,
        endpoint.transport,
        "transport capability check failed",
      );
      return;
    }
    if (!supported) {
      this._tryPlanCandidate(
        generation,
        affinityKey,
        candidates,
        resolver,
        index + 1,
        attempted,
      );
      return;
    }

    if (!resolver) {
      this._dialPlanCandidate(
        generation,
        affinityKey,
        candidates,
        resolver,
        index,
        { ...endpoint },
      );
      return;
    }

    const controller = this._attemptAbort;
    if (!controller) {
      return;
    }
    let result: ConnectOptions | Promise<ConnectOptions>;
    try {
      result = resolver(cloneRealtimeEndpoint(endpoint), controller.signal);
    } catch {
      this._finishPlanFailure(
        generation,
        endpoint.transport,
        "connection options resolution failed",
      );
      return;
    }

    if (result != null && typeof (result as Promise<ConnectOptions>).then === "function") {
      void Promise.resolve(result).then(
        (resolved) => {
          if (!this._isCurrentGeneration(generation) || controller.signal.aborted) {
            return;
          }
          let options: ConnectOptions;
          try {
            options = resolvedConnectOptions(endpoint, resolved);
          } catch {
            this._finishPlanFailure(
              generation,
              endpoint.transport,
              "connection options resolution failed",
            );
            return;
          }
          this._dialPlanCandidate(
            generation,
            affinityKey,
            candidates,
            resolver,
            index,
            options,
          );
        },
        () => {
          if (!this._isCurrentGeneration(generation) || controller.signal.aborted) {
            return;
          }
          this._finishPlanFailure(
            generation,
            endpoint.transport,
            "connection options resolution failed",
          );
        },
      );
      return;
    }

    let options: ConnectOptions;
    try {
      options = resolvedConnectOptions(endpoint, result as ConnectOptions);
    } catch {
      this._finishPlanFailure(
        generation,
        endpoint.transport,
        "connection options resolution failed",
      );
      return;
    }
    this._dialPlanCandidate(
      generation,
      affinityKey,
      candidates,
      resolver,
      index,
      options,
    );
  }

  private _dialPlanCandidate(
    generation: number,
    affinityKey: string,
    candidates: RealtimeEndpoint[],
    resolver: ConnectOptionsResolver | undefined,
    index: number,
    options: ConnectOptions,
  ): void {
    if (!this._isCurrentGeneration(generation)) {
      return;
    }
    const dialOptions: InternalConnectOptions = {
      ...options,
      serverCertificateHashes: options.serverCertificateHashes?.map(
        cloneCertificateHash,
      ),
      [suppressTransportLogs]: true,
    };
    console.debug(
      `golem-js: connecting transport=${options.transport} url=${redactURL(options.url)}`,
    );

    let channel: ReliableMessageChannel;
    try {
      channel = this._createChannel(dialOptions);
    } catch (error) {
      if (isTerminalPreOpenFailure(error)) {
        this._finishPlanFailure(
          generation,
          options.transport,
          "realtime authorization or revision rejected",
        );
        return;
      }
      this._tryPlanCandidate(
        generation,
        affinityKey,
        candidates,
        resolver,
        index + 1,
        true,
      );
      return;
    }

    let phase: "opening" | "open" | "done" = "opening";
    let timeout: ReturnType<typeof setTimeout> | undefined;
    const clearEstablishmentTimeout = () => {
      if (timeout !== undefined) {
        clearTimeout(timeout);
        if (this._attemptTimeout === timeout) {
          this._attemptTimeout = undefined;
        }
        timeout = undefined;
      }
    };
    const closeThen = (continuation?: () => void) => {
      let result: void | Promise<void>;
      try {
        result = channel.close();
      } catch {
        continuation?.();
        return;
      }
      if (result != null && typeof (result as Promise<void>).then === "function") {
        void Promise.resolve(result).then(
          () => continuation?.(),
          () => continuation?.(),
        );
        return;
      }
      continuation?.();
    };
    const advanceFallback = () => {
      if (phase !== "opening" || !this._isCurrentGeneration(generation)) {
        return;
      }
      phase = "done";
      clearEstablishmentTimeout();
      if (this._channel === channel) {
        this._channel = null;
      }
      closeThen(() => {
        if (!this._isCurrentGeneration(generation)) {
          return;
        }
        this._tryPlanCandidate(
          generation,
          affinityKey,
          candidates,
          resolver,
          index + 1,
          true,
        );
      });
    };

    this._channel = channel;
    channel.onClose((_info) => {
      if (!this._isCurrentGeneration(generation)) {
        return;
      }
      if (phase === "opening") {
        if (isTerminalPreOpenFailure(_info)) {
          phase = "done";
          clearEstablishmentTimeout();
          if (this._channel === channel) {
            this._channel = null;
          }
          closeThen(() => this._finishPlanFailure(
            generation,
            options.transport,
            "realtime authorization or revision rejected",
          ));
          return;
        }
        advanceFallback();
        return;
      }
      if (phase !== "open" || this._channel !== channel) {
        return;
      }
      phase = "done";
      clearEstablishmentTimeout();
      this._channel = null;
      this._connectionOpened = false;
      this._attemptAbort = undefined;
      this._clearQueuedFrames();
      this._clearSessionState();
      const info = sanitizeDisconnectInfo(options.transport, {
        wasClean: _info.wasClean,
        code: _info.code,
        reason: _info.reason,
        error: _info.error == null
          ? undefined
          : sanitizedTransportError(`${options.transport} transport failed`),
      });
      logDisconnect(options.transport, info);
      this._setConnectionState({ type: "disconnected", info });
      if (this._isCurrentGeneration(generation)) this._onDisconnect?.(info);
    });
    this._bindMessageCallbacks(channel, () => phase === "open" && this._isCurrentChannel(generation, channel));
    channel.onOpen(() => {
      if (phase !== "opening" || !this._isCurrentChannel(generation, channel)) {
        closeThen();
        return;
      }
      phase = "open";
      clearEstablishmentTimeout();
      this._attemptAbort = undefined;
      this._connectionOpened = true;
      if (options.transport === "websocket" && this._planAffinityKey === affinityKey) {
        this._stickyWebSocket = true;
      }
      this._setConnectionState({ type: "connected", transport: options.transport });
      if (this._isCurrentChannel(generation, channel)) this._onConnect?.();
    });

    if (phase === "opening" && options.transport === "webtransport") {
      timeout = setTimeout(advanceFallback, webTransportEstablishmentTimeoutMs);
      this._attemptTimeout = timeout;
    }
  }

  private _finishPlanFailure(
    generation: number,
    transport: TransportKind,
    reason: string,
  ): void {
    if (
      !this._isCurrentGeneration(generation) ||
      this._finalizedGeneration === generation
    ) {
      return;
    }
    this._finalizedGeneration = generation;
    this._clearAttemptTimeout();
    this._attemptAbort = undefined;
    this._channel = null;
    this._connectionOpened = false;
    this._clearQueuedFrames();
    this._clearSessionState();
    const info: DisconnectInfo = {
      wasClean: false,
      reason,
      error: sanitizedTransportError(reason),
    };
    logDisconnect(transport, info);
    this._setConnectionState({ type: "disconnected", info });
    if (this._isCurrentGeneration(generation)) this._onDisconnect?.(info);
  }

  private _beginConnection(nextState: "connecting" | "idle" = "connecting"): number {
    const channel = this._channel;
    const notifyCleanDisconnect = channel != null && this._connectionOpened;
    const generation = ++this._connectionGeneration;
    this._attemptAbort?.abort();
    this._attemptAbort = undefined;
    this._clearAttemptTimeout();
    this._channel = null;
    this._connectionOpened = false;
    this._clearQueuedFrames();
    this._clearSessionState();
    try {
      const closeResult = channel?.close();
      if (
        closeResult != null &&
        typeof (closeResult as Promise<void>).then === "function"
      ) {
        void Promise.resolve(closeResult).catch(() => {});
      }
    } catch {
      // Closing a superseded channel must not block the new attempt.
    }
    if (notifyCleanDisconnect) {
      const info: DisconnectInfo = {
        code: 1000,
        reason: "client disconnect",
        wasClean: true,
      };
      this._setConnectionState({ type: "disconnected", info });
      if (this._isCurrentGeneration(generation)) this._onDisconnect?.(info);
    }
    if (this._isCurrentGeneration(generation) && (!notifyCleanDisconnect || nextState === "connecting")) {
      this._setConnectionState({ type: nextState });
    }
    return generation;
  }

  private _clearAttemptTimeout(): void {
    if (this._attemptTimeout === undefined) {
      return;
    }
    clearTimeout(this._attemptTimeout);
    this._attemptTimeout = undefined;
  }

  private _isCurrentGeneration(generation: number): boolean {
    return generation === this._connectionGeneration;
  }

  private _isCurrentChannel(
    generation: number,
    channel: ReliableMessageChannel,
  ): boolean {
    return this._isCurrentGeneration(generation) && this._channel === channel;
  }

  /** Send a command over reliable-unordered datagrams, or the reliable stream when unavailable. */
  send(cmd: object): void {
    this._sendCommand(cmd, "reliableUnordered");
  }

  /** Send a command over reliable-ordered datagrams, or the reliable stream when unavailable. */
  sendOrdered(cmd: object): void {
    this._sendCommand(cmd, "reliableOrdered");
  }

  private _sendCommand(
    cmd: object,
    lane: "reliableUnordered" | "reliableOrdered",
  ): void {
    const channel = this._channel;
    if (!channel?.connected) {
      return;
    }

    const frame = this._encode(cmd);
    const datagramChannel = channel[lane];
    if (datagramChannel) {
      if (frame.byteLength > datagramChannel.maxDatagramBytes) {
        const laneName = lane === "reliableUnordered" ? "reliable unordered" : "reliable ordered";
        throw new Error(
          `golem-js: encoded ${laneName} command size ${frame.byteLength} exceeds max ${datagramChannel.maxDatagramBytes}`,
        );
      }
      datagramChannel.send(frame);
      return;
    }

    const frameBytes = clientPacketEntrySize(frame);
    if (frameBytes > channel.maxMessageBytes) {
      throw new Error(
        `golem-js: encoded command size ${frameBytes} exceeds max reliable message ${channel.maxMessageBytes}`,
      );
    }

    if (this._queuedBytes > 0 && this._queuedBytes + frameBytes > channel.maxMessageBytes) {
      this._flushQueuedFrames();
    }

    this._queuedFrames.push(frame);
    this._queuedBytes += frameBytes;
    this._scheduleFlush();
  }

  get connected(): boolean {
    return this._channel?.connected ?? false;
  }

  /** The open transport, including after fallback or reconnect. Undefined until open and after disconnect. */
  get connectedTransport(): TransportKind | undefined {
    const state = this._connectionState;
    return this.connected && state.type === "connected" ? state.transport : undefined;
  }

  /** Current transport state; cancelling a pending connection returns to idle. */
  get connectionState(): GameClientConnectionState {
    return this._connectionState;
  }

  /**
   * Space announced by the server for the current connection. It is 0 before
   * the first space change and resets to 0 on connect and disconnect without a
   * space-changed notification.
   */
  get space(): number {
    return this._space;
  }

  /**
   * Latest stream or timed movement batch tick. Use onMovement for the
   * time of the individual sample. Idle sessions get the tick about
   * once per second. Undefined until the first tick on a connection, and
   * always for servers that do not send ticks.
   */
  get serverTick(): number | undefined {
    return this._serverClock.tick;
  }

  /** The server's ticks per second, once a tick has arrived. */
  get serverTickRate(): number | undefined {
    return this._serverClock.tickRate;
  }

  /**
   * Estimated current server tick, fractional (12.5 is half way through tick
   * 12): smoothed against network jitter and never decreasing while ticks
   * arrive. It trails the server by about the one-way latency, like the
   * updates themselves. Without ticks it runs on for at most two seconds past
   * the last one and holds (`isServerTickStale`); the next tick re-anchors it,
   * which may move it back. Undefined until the first tick on a connection.
   * `now` is a time from the client's clock (`GameClientOptions.now`, by
   * default `performance.now()`).
   */
  estimateServerTick(now: number = this._now()): number | undefined {
    return this._serverClock.estimate(now);
  }

  /**
   * Whether no server tick arrived in the two seconds before `now`, so
   * `estimateServerTick` no longer follows the server: the server is paused
   * or unreachable, or this tab did not receive for a while. True until the
   * first tick on a connection.
   */
  isServerTickStale(now: number = this._now()): boolean {
    return this._serverClock.stale(now);
  }

  /**
   * Time on the client's clock at which `estimateServerTick` reaches `tick`
   * (in the past for a tick already reached), at the current estimate.
   * Undefined until the first tick on a connection.
   */
  serverTickTime(tick: number): number | undefined {
    return this._serverClock.tickTime(tick);
  }

  /**
   * Observe space changes. Listeners run synchronously when the server's
   * SpaceChanged message is applied, before any entity, world or event frame
   * that follows it. Connect and disconnect resets are not reported.
   */
  subscribeSpaceChanged(listener: (oldSpace: number, newSpace: number) => void): () => void {
    this._spaceChangedListeners.add(listener);
    return () => {
      this._spaceChangedListeners.delete(listener);
    };
  }

  /** Observe current and subsequent transport states; observers may cancel or replace the connection. */
  subscribeConnectionState(listener: (state: GameClientConnectionState) => void): () => void {
    this._connectionStateListeners.add(listener);
    listener(this._connectionState);
    return () => {
      this._connectionStateListeners.delete(listener);
    };
  }

  private _setConnectionState(state: GameClientConnectionState): void {
    this._connectionState = state;
    for (const listener of [...this._connectionStateListeners]) {
      if (this._connectionState !== state) {
        break;
      }
      if (this._connectionStateListeners.has(listener)) listener(state);
    }
  }

  private _scheduleFlush(): void {
    if (this._flushScheduled) {
      return;
    }
    this._flushScheduled = true;
    const generation = this._connectionGeneration;
    scheduleMicrotask(() => {
      if (!this._isCurrentGeneration(generation)) {
        return;
      }
      this._flushScheduled = false;
      this._flushQueuedFrames();
    });
  }

  private _flushQueuedFrames(): void {
    if (this._queuedFrames.length === 0) {
      return;
    }

    const channel = this._channel;
    const frames = this._queuedFrames;
    this._clearQueuedFrames();

    if (!channel?.connected) {
      return;
    }

    let packetFrames: Uint8Array[] = [];
    let packetBytes = 0;
    for (const frame of frames) {
      const frameBytes = clientPacketEntrySize(frame);
      if (packetBytes > 0 && packetBytes + frameBytes > channel.maxMessageBytes) {
        this._sendPacket(channel, packetFrames);
        packetFrames = [];
        packetBytes = 0;
      }
      packetFrames.push(frame);
      packetBytes += frameBytes;
    }

    if (packetFrames.length > 0) {
      this._sendPacket(channel, packetFrames);
    }
  }

  private _sendPacket(channel: ReliableMessageChannel, frames: Uint8Array[]): void {
    const packet = this._encodePacket(frames);
    if (packet.byteLength > channel.maxMessageBytes) {
      console.error(
        `golem-js: encoded ClientPacket size ${packet.byteLength} exceeds max reliable message ${channel.maxMessageBytes}`,
      );
      return;
    }
    channel.send(packet);
  }

  private _bindMessageCallbacks(channel: ReliableMessageChannel, isActive: () => boolean): void {
    channel.onMessage((bytes) => {
      if (isActive()) {
        this._handleMessage(bytes);
      }
    });
    channel.onUnreliableStateMessage?.((bytes) => {
      if (isActive()) {
        this._handleCompactStateBatch(bytes);
      }
    });
    channel.onReliableUnorderedMessage?.((bytes) => {
      if (isActive()) {
        this._handleCompactStateBatch(bytes);
      }
    });
    channel.onReliableOrderedMessage?.((bytes) => {
      if (isActive()) {
        this._handleCompactStateBatch(bytes);
      }
    });
    channel.onEventualStateMessage?.((bytes) => {
      if (isActive()) {
        this._handleCompactStateBatch(bytes);
      }
    });
  }

  private _handleMessage(bytes: Uint8Array): void {
    // A callback may disconnect or reconnect; later fields belong to the old connection.
    const generation = this._connectionGeneration;
    const live = () => this._isCurrentGeneration(generation);
    visitServerMessage(bytes, {
      entityUpdate: payload => {
        if (!live()) return;
        const update = this._decode(payload);
        if (this.entities.applyTimedUpdate) this.entities.applyTimedUpdate(update, this._streamTick);
        else this.entities.applyUpdate(update);
      },
      worldUpdate: this._decodeWorld && this.world
        ? payload => {
          if (live()) this.world!.applyUpdate(this._decodeWorld!(payload));
        }
        : undefined,
      serverEvent: this.events
        ? payload => {
          if (live()) this.events!.applyRaw(payload);
        }
        : undefined,
      spaceChanged: payload => {
        if (live()) this._applySpaceChanged(payload);
      },
      spaceSettled: payload => {
        if (live()) this._applySpaceSettled(payload);
      },
      worldCleared: payload => {
        if (live()) this._applyWorldCleared(decodeWorldCleared(payload));
      },
      serverTick: payload => {
        if (!live()) return;
        const { tick, tickRate } = decodeServerTick(payload);
        if (tickRate > 0) this._streamTick = tick;
        if (tickRate !== this.serverTickRate || tick >= (this.serverTick ?? 0))
          this._serverClock.observe(tick, tickRate, this._now());
        if (this.serverTickRate && this._spaceTransition === undefined && this._heldBatches.length) {
          this._replayHeldBatches(this._connectionGeneration);
        }
      },
    });
  }

  /** Open or supersede a transition and notify before the following frames apply. */
  private _applySpaceChanged(payload: Uint8Array): void {
    const { space, transition } = decodeSpaceChanged(payload);
    this._spaceTransition = transition;
    this._currentTransition = transition;
    const oldSpace = this._space;
    this._space = space;
    if (oldSpace === space) {
      return;
    }
    const generation = this._connectionGeneration;
    for (const listener of [...this._spaceChangedListeners]) {
      if (!this._isCurrentGeneration(generation) || this._space !== space) {
        break;
      }
      if (this._spaceChangedListeners.has(listener)) listener(oldSpace, space);
    }
  }

  /**
   * Close the matching transition, apply the batches held during it in arrival
   * order (the generated managers' revision fence drops superseded state, and
   * event records of an older transition are dropped) and acknowledge it with
   * SpaceAck. A failed SpaceAck send closes the connection, since the server
   * would keep the session gated.
   */
  private _applySpaceSettled(payload: Uint8Array): void {
    const transition = decodeSpaceSettled(payload);
    if (this._spaceTransition !== transition) {
      return;
    }
    const generation = this._connectionGeneration;
    this._replayHeldBatches(generation);
    const channel = this._channel;
    if (this._isCurrentGeneration(generation) && channel?.connected) {
      try {
        channel.send(encodeSpaceAck(transition));
      } catch {
        this._failConnection("space ack send failed");
      }
    }
  }

  /** Clear one world type through the world manager's optional clearWorld. */
  private _applyWorldCleared(name: string): void {
    this.world?.clearWorld?.(name);
  }

  private _replayHeldBatches(generation: number): void {
    const held = this._heldBatches;
    this._clearSpaceTransition();
    for (const batch of held) {
      if (!this._isCurrentGeneration(generation)) return;
      if (!this.serverTickRate && isTimedMovementBatch(batch)) this._handleCompactStateBatch(batch);
      else this._applyCompactStateBatch(batch);
    }
  }

  private _movementBatchTick(bytes: Uint8Array): number {
    const low = new DataView(bytes.buffer, bytes.byteOffset + bytes.length - 4, 4).getUint32(0);
    const anchor = this.serverTick;
    return anchor === undefined ? low : Math.max(0, anchor + ((low - anchor) | 0));
  }

  private _handleCompactStateBatch(bytes: Uint8Array): void {
    if (isTimedMovementBatch(bytes) && this.serverTickRate) {
      const batch = this._movementBatchTick(bytes);
      if (batch > (this.serverTick ?? 0)) this._serverClock.observe(batch, this.serverTickRate, this._now());
    }
    // Bound pre-clock batches using the same queue as transitions. The
    // stream tick resolves the 32-bit epoch even on a long-running server.
    const needsAnchor = isTimedMovementBatch(bytes) && !this.serverTickRate;
    if (this._spaceTransition === undefined && !needsAnchor) {
      this._applyCompactStateBatch(bytes);
      return;
    }
    if (
      this._heldBatches.length >= maxHeldSpaceTransitionBatches ||
      this._heldBytes + bytes.byteLength > maxHeldSpaceTransitionBytes
    ) {
      this._failConnection("space transition hold-back overflow");
      return;
    }
    this._heldBatches.push(bytes.slice());
    this._heldBytes += bytes.byteLength;
  }

  private _applyCompactStateBatch(bytes: Uint8Array): void {
    if (!this.entities.applyCompactUpdate) {
      throw new Error("golem-js: EntityManager does not support compact state updates");
    }
    // A callback may disconnect or reconnect; later frames belong to the old connection.
    const generation = this._connectionGeneration;
    if (isTimedMovementBatch(bytes)) {
      const batch = this._movementBatchTick(bytes);
      const end = bytes.length - 4;
      for (let i = 0; i < end;) {
        if (!this._isCurrentGeneration(generation) || end - i < 4) return;
        const age = bytes[i] * 256 + bytes[i + 1];
        const n = (bytes[i + 2] & (i === 0 ? 127 : 255)) * 256 + bytes[i + 3];
        i += 4;
        if (!n || n > end - i) return;
        const frame = bytes.subarray(i, i + n);
        if (age && this.entities.applyTimedCompactUpdate)
          this.entities.applyTimedCompactUpdate(frame, batch, age === 65535 || age > batch ? 0 : batch - age + 1);
        else this.entities.applyCompactUpdate(frame);
        i += n;
      }
      return;
    }
    for (const frame of decodeReliableBatchPayload(bytes)) {
      if (!this._isCurrentGeneration(generation)) return;
      // Event records start with a zero tag; a compact record's varint entity ID never does.
      if (frame.byteLength > 0 && frame[0] === eventRecordTag) {
        const record = decodeEventRecord(frame);
        // Records of a transition the session already left (or malformed
        // ones) are dropped.
        if (record !== undefined && record.transition >= this._currentTransition) {
          this.events?.applyRaw(record.event);
        }
        continue;
      }
      this.entities.applyCompactUpdate(frame);
    }
  }

  private _clearQueuedFrames(): void {
    this._queuedFrames = [];
    this._queuedBytes = 0;
    this._flushScheduled = false;
  }

  private _clearSpaceTransition(): void {
    this._spaceTransition = undefined;
    this._heldBatches = [];
    this._heldBytes = 0;
  }

  /** Drop per-connection replica state: entities, space, transitions and any open transition. */
  private _clearSessionState(): void {
    this._space = 0;
    this._serverClock.reset();
    this._streamTick = 0;
    this._currentTransition = 0;
    this._clearSpaceTransition();
    this.entities.clear?.();
  }

  /** Close the established connection after a client protocol failure. */
  private _failConnection(reason: string): void {
    const channel = this._channel;
    if (channel == null) {
      return;
    }
    const generation = ++this._connectionGeneration;
    this._attemptAbort?.abort();
    this._attemptAbort = undefined;
    this._clearAttemptTimeout();
    this._channel = null;
    this._connectionOpened = false;
    this._clearQueuedFrames();
    this._clearSessionState();
    try {
      const closeResult = channel.close();
      if (
        closeResult != null &&
        typeof (closeResult as Promise<void>).then === "function"
      ) {
        void Promise.resolve(closeResult).catch(() => {});
      }
    } catch {
      // The failure is still reported when closing the channel throws.
    }
    const info: DisconnectInfo = {
      wasClean: false,
      reason,
      error: sanitizedTransportError(reason),
    };
    console.error("golem-js: disconnected was_clean=false reason=" + reason);
    this._setConnectionState({ type: "disconnected", info });
    if (this._isCurrentGeneration(generation)) this._onDisconnect?.(info);
  }

  /** Replace the legacy connected callback; multicast observers are unaffected. */
  onConnect(fn: () => void): void { this._onConnect = fn; }
  /** Replace the legacy disconnected callback; multicast observers are unaffected. */
  onDisconnect(fn: (ev: DisconnectInfo) => void): void { this._onDisconnect = fn; }
}

class WebSocketReliableChannel implements ReliableMessageChannel {
  readonly maxMessageBytes = maxWebSocketPayloadBytes;
  readonly unreliable = undefined;
  readonly reliableUnordered = undefined;
  readonly reliableOrdered = undefined;
  private _ws: WebSocket;
  private _onOpen?: () => void;
  private _onMessage?: (bytes: Uint8Array) => void;
  private _onClose?: (info: DisconnectInfo) => void;
  private _closedNotified = false;
  private _logFailures: boolean;

  constructor(url: string, logFailures = true) {
    this._logFailures = logFailures;
    const redacted = redactURL(url);
    try {
      this._ws = new WebSocket(url);
    } catch {
      throw sanitizedTransportError("websocket connection setup failed");
    }
    this._ws.binaryType = "arraybuffer";
    this._ws.onopen = () => this._onOpen?.();
    this._ws.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) {
        this._onMessage?.(new Uint8Array(ev.data));
      }
    };
    this._ws.onerror = (ev) => {
      // Browser ErrorEvent messages can repeat the full credential-bearing URL.
      if (this._logFailures) {
        console.error(`golem-js: websocket error url=${redacted} type=${ev.type}`);
      }
    };
    this._ws.onclose = (ev) => {
      const info: DisconnectInfo = {
        code: ev.code,
        reason: ev.reason,
        wasClean: ev.wasClean,
      };
      this._notifyClose(info);
    };
  }

  get connected(): boolean {
    return this._ws.readyState === WebSocket.OPEN;
  }

  close(): void {
    if (this._ws.readyState === WebSocket.OPEN) {
      this._ws.send(clientCloseControlFrame);
    }
    this._ws.close();
  }

  send(bytes: Uint8Array): void {
    try {
      this._ws.send(bytes);
    } catch {
      this._notifyClose({ wasClean: false, error: sanitizedTransportError("websocket send failed") });
    }
  }

  onOpen(fn: () => void): void { this._onOpen = fn; }
  onMessage(fn: (bytes: Uint8Array) => void): void { this._onMessage = fn; }
  onUnreliableStateMessage(_fn: (bytes: Uint8Array) => void): void {}
  onReliableUnorderedMessage(_fn: (bytes: Uint8Array) => void): void {}
  onReliableOrderedMessage(_fn: (bytes: Uint8Array) => void): void {}
  onEventualStateMessage(_fn: (bytes: Uint8Array) => void): void {}
  onClose(fn: (info: DisconnectInfo) => void): void { this._onClose = fn; }

  private _notifyClose(info: DisconnectInfo): void {
    if (this._closedNotified) {
      return;
    }
    this._closedNotified = true;
    const safeInfo = sanitizeDisconnectInfo("websocket", info);
    if (this._logFailures) {
      logDisconnect("websocket", safeInfo);
    }
    this._onClose?.(safeInfo);
  }
}

/**
 * Create a built-in reliable channel for the requested transport. WebTransport
 * runs in a dedicated worker when one is available (see
 * configureTransportWorker), otherwise on the main thread.
 */
export function createChannel(options: ConnectOptions): ReliableMessageChannel {
  const logFailures = !(options as InternalConnectOptions)[suppressTransportLogs];
  if (options.transport === "webtransport") {
    const worker = typeof globalThis.WebTransport === "function" ? spawnTransportWorker() : undefined;
    if (worker) {
      return new WorkerWebTransportChannel(worker, options, logFailures);
    }
    return new WebTransportReliableChannel(options, logFailures);
  }
  return new WebSocketReliableChannel(options.url, logFailures);
}

type ServerMessageHandlers = {
  [K in keyof ServerMessage]?: (payload: Uint8Array) => void;
} & {
  spaceChanged?: (payload: Uint8Array) => void;
  spaceSettled?: (payload: Uint8Array) => void;
  worldCleared?: (payload: Uint8Array) => void;
  serverTick?: (payload: Uint8Array) => void;
};

function visitServerMessage(bytes: Uint8Array, handlers: ServerMessageHandlers): void {
  const r = new PbReader(bytes);
  while (!r.done) {
    const { field, wire } = r.tag();
    const handler = field === 1 ? handlers.entityUpdate
      : field === 2 ? handlers.worldUpdate
      : field === 3 ? handlers.serverEvent
      : field === 4 ? handlers.spaceChanged
      : field === 5 ? handlers.spaceSettled
      : field === 6 ? handlers.worldCleared
      : field === 7 ? handlers.serverTick : undefined;
    if (wire === 2 && handler) handler(r.bytes());
    else r.skip(wire);
  }
}

/** Decode SpaceChanged{uint32 space = 1; uint64 transition = 2}; absent fields are zero. */
function decodeSpaceChanged(bytes: Uint8Array): { space: number; transition: number } {
  let space = 0;
  let transition = 0;
  const r = new PbReader(bytes);
  while (!r.done) {
    const { field, wire } = r.tag();
    if (field === 1 && wire === 0) space = r.uint32();
    else if (field === 2 && wire === 0) transition = r.uint64();
    else r.skip(wire);
  }
  return { space, transition };
}

/** Decode SpaceSettled{uint64 transition = 1}. */
function decodeSpaceSettled(bytes: Uint8Array): number {
  let transition = 0;
  const r = new PbReader(bytes);
  while (!r.done) {
    const { field, wire } = r.tag();
    if (field === 1 && wire === 0) transition = r.uint64();
    else r.skip(wire);
  }
  return transition;
}

/**
 * Decode a datagram event record: `00 <event>` (transition 0) or
 * `00 00 <uvarint transition> <event>`. A valid non-empty ServerEvent never
 * starts with a zero byte, so a second zero marks the tagged form. Returns
 * undefined for a truncated or overlong transition varint.
 */
function decodeEventRecord(frame: Uint8Array): { transition: number; event: Uint8Array } | undefined {
  if (frame.byteLength < 2 || frame[1] !== eventRecordTag) {
    return { transition: 0, event: frame.subarray(1) };
  }
  let transition = 0;
  let scale = 1;
  for (let pos = 2; pos < frame.byteLength && pos < 12; pos++) {
    const b = frame[pos];
    transition += (b & 0x7f) * scale;
    if (b < 0x80) {
      return { transition, event: frame.subarray(pos + 1) };
    }
    scale *= 128;
  }
  return undefined;
}

/** Decode ServerTick{uint64 tick = 1; uint32 tick_rate = 2}; absent fields are zero. */
function decodeServerTick(bytes: Uint8Array): { tick: number; tickRate: number } {
  let tick = 0;
  let tickRate = 0;
  const r = new PbReader(bytes);
  while (!r.done) {
    const { field, wire } = r.tag();
    if (field === 1 && wire === 0) tick = r.uint64();
    else if (field === 2 && wire === 0) tickRate = r.uint32();
    else r.skip(wire);
  }
  return { tick, tickRate };
}

/** Decode WorldCleared{string name = 1}. */
function decodeWorldCleared(bytes: Uint8Array): string {
  let name = "";
  const r = new PbReader(bytes);
  while (!r.done) {
    const { field, wire } = r.tag();
    if (field === 1 && wire === 2) name = r.string();
    else r.skip(wire);
  }
  return name;
}

/** Encode the SpaceAck control frame: prefix plus big-endian uint64 transition. */
function encodeSpaceAck(transition: number): Uint8Array {
  const out = new Uint8Array(clientSpaceAckControlBytes);
  out.set(clientSpaceAckControlFrame, 0);
  const view = new DataView(out.buffer, out.byteOffset, out.byteLength);
  const prefix = clientSpaceAckControlFrame.byteLength;
  view.setUint32(prefix, Math.floor(transition / 0x1_0000_0000), false);
  view.setUint32(prefix + 4, transition >>> 0, false);
  return out;
}

/** Encode the EntityResync control frame: prefix plus big-endian uint64 entity id. */
function encodeEntityResync(entityId: number): Uint8Array {
  const out = new Uint8Array(clientEntityResyncControlBytes);
  out.set(clientEntityResyncControlFrame, 0);
  const view = new DataView(out.buffer, out.byteOffset, out.byteLength);
  const prefix = clientEntityResyncControlFrame.byteLength;
  view.setUint32(prefix, Math.floor(entityId / 0x1_0000_0000), false);
  view.setUint32(prefix + 4, entityId >>> 0, false);
  return out;
}

/** Decode a ServerMessage envelope, extracting the inner payload by field tag. */
export function unwrapServerMessage(bytes: Uint8Array): ServerMessage {
  const result: ServerMessage = {};
  visitServerMessage(bytes, {
    entityUpdate: payload => { result.entityUpdate = payload; },
    worldUpdate: payload => { result.worldUpdate = payload; },
    serverEvent: payload => { result.serverEvent = payload; },
  });
  return result;
}

function isTimedMovementBatch(bytes: Uint8Array): boolean {
  return bytes.length >= 8 && (bytes[2] & 128) !== 0;
}
