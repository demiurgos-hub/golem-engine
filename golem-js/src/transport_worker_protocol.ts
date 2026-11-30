// Messages between the main-thread WorkerWebTransportChannel and the transport
// worker host. Every message travels over the worker's single port, which
// delivers in order: inbound stream frames and datagram records keep their
// relative order, so an ACK sent by the worker never overtakes the record it
// covers on its way to GameClient.
import type { WireDisconnectInfo } from "./transport_errors.js";

/** Inbound record kinds, in the order GameClient's channel callbacks are named. */
export const inboundStream = 0;
export const inboundUnreliable = 1;
export const inboundReliableUnordered = 2;
export const inboundReliableOrdered = 3;
export const inboundEventualState = 4;
export type InboundKind = 0 | 1 | 2 | 3 | 4;

/** Optional datagram handlers registered on the proxy; the worker only relays registered lanes. */
export const handlerUnreliable = 1;
export const handlerReliableUnordered = 2;
export const handlerReliableOrdered = 4;
export const handlerEventualState = 8;

/** The main thread credits the worker after consuming this many inbound bytes. */
export const transportWorkerCreditBytes = 256 * 1024;
/** The worker closes the session when this many posted bytes are still uncredited. */
export const transportWorkerBacklogBytes = 32 * 1024 * 1024;
/** Worker heartbeat period; the main thread reports a dead worker after the watchdog delay. */
export const transportWorkerAliveIntervalMs = 1000;
export const transportWorkerWatchdogMs = 5000;
/** Upper bound for a graceful worker close before it is terminated. */
export const transportWorkerCloseTimeoutMs = 600;

export interface TransportWorkerConnectMessage {
  type: "connect";
  url: string;
  serverCertificateHashes?: { algorithm: string; value: ArrayBuffer }[];
  eventualAckIntervalMs?: number;
  logFailures: boolean;
  handlers: number;
}

export type MainToWorkerMessage =
  | TransportWorkerConnectMessage
  | { type: "handlers"; handlers: number }
  | { type: "send"; bytes: ArrayBuffer }
  | { type: "lane"; lane: 1 | 2 | 3; bytes: ArrayBuffer }
  | { type: "credit"; bytes: number }
  | { type: "close" };

export type WorkerToMainMessage =
  | { type: "hello" }
  | { type: "unsupported" }
  | { type: "open" }
  | { type: "in"; batch: [InboundKind, ArrayBuffer][] }
  | { type: "closed"; info: WireDisconnectInfo }
  | { type: "closeDone" }
  | { type: "alive" };

/** The worker global scope, or one end of a MessageChannel in tests. */
export interface TransportWorkerPort {
  postMessage(message: unknown, transfer?: Transferable[]): void;
  addEventListener(type: "message", listener: (event: { data: unknown }) => void): void;
}
