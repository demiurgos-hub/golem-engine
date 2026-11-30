import type {
  DisconnectInfo,
  ReliableMessageChannel,
  ReliableOrderedMessageChannel,
  ReliableUnorderedMessageChannel,
  UnreliableMessageChannel,
  WebTransportConnectOptions,
} from "./client.js";
import { normalizeCertificateHash } from "./certificate_hash.js";
import { redactURL } from "./credential_sanitization.js";
import { logDisconnect, sanitizeDisconnectInfo, sanitizedTransportError } from "./transport_errors.js";
import {
  ReliableFrameReader,
  clientCloseControlFrame,
  isReliableBatchPayload,
  maxReliableMessageBytes,
  waitForSettlement,
  writeReliableFrame,
} from "./transport_framing.js";

const maxWebTransportDatagramBytes = 1200;
const datagramAckMaskWordCount = 4;
const datagramAckMaskWordBytes = 4;
const datagramAckMaskBytes = datagramAckMaskWordCount * datagramAckMaskWordBytes;
const datagramPacketHeaderBytes = 2 + 2 + datagramAckMaskBytes + 1;
const datagramLaneHeaderBytes = 1;
const datagramReliableMessageIDBytes = 2;
const datagramReliableOrderedSequenceBytes = 2;
const datagramEventualStateTokenBytes = 8;
const maxUnreliableDatagramPayloadBytes =
  maxWebTransportDatagramBytes - datagramPacketHeaderBytes - datagramLaneHeaderBytes;
const maxReliableUnorderedDatagramPayloadBytes =
  maxWebTransportDatagramBytes - datagramPacketHeaderBytes - datagramLaneHeaderBytes - datagramReliableMessageIDBytes;
const maxReliableOrderedDatagramPayloadBytes =
  maxWebTransportDatagramBytes - datagramPacketHeaderBytes - datagramLaneHeaderBytes - datagramReliableMessageIDBytes - datagramReliableOrderedSequenceBytes;
const maxEventualStateDatagramPayloadBytes =
  maxWebTransportDatagramBytes - datagramPacketHeaderBytes - datagramLaneHeaderBytes - datagramEventualStateTokenBytes;
const datagramPacketAckWindow = datagramAckMaskWordCount * 32;
const datagramReliableRetryBaseDelayMs = 75;
const datagramReliableRetryMaxDelayMs = 400;
const datagramReliableRetryLimit = 8;
const datagramReliableMessageTTLms = 3000;
const datagramReliableOrderedGapTimeoutMs = 3000;
const datagramAckCoalesceDelayMs = 1;
const datagramSchedulerIntervalMs = 2;
const datagramResendBudgetPerWake = 16;
const clientReliableAckControlFrame = new Uint8Array([0x00, 0x4f, 0x47, 0x53, 0x02]);
const clientReliableAckControlHeaderBytes = clientReliableAckControlFrame.byteLength + 2 + datagramAckMaskBytes;
const webTransportCloseFrameTimeoutMs = 100;
const webTransportCloseCompletionTimeoutMs = 250;

const datagramFlagAckOnly = 1;

export type DatagramLane = 1 | 2 | 3 | 4;
type AckMask = [number, number, number, number];

export const datagramLaneUnreliable: DatagramLane = 1;
export const datagramLaneReliableUnordered: DatagramLane = 2;
export const datagramLaneReliableOrdered: DatagramLane = 3;
export const datagramLaneEventualState: DatagramLane = 4;

/** Datagram payload budget of each sendable lane. */
export function maxLanePayloadBytes(lane: DatagramLane): number {
  return lane === datagramLaneUnreliable
    ? maxUnreliableDatagramPayloadBytes
    : lane === datagramLaneReliableOrdered
      ? maxReliableOrderedDatagramPayloadBytes
      : maxReliableUnorderedDatagramPayloadBytes;
}

/** Throw synchronously when a payload exceeds its lane budget; there is no stream fallback. */
export function assertLanePayload(lane: DatagramLane, bytes: Uint8Array): void {
  const maxBytes = maxLanePayloadBytes(lane);
  if (bytes.byteLength <= maxBytes) {
    return;
  }
  if (lane === datagramLaneUnreliable) {
    throw new Error(
      `golem-js: datagram size ${bytes.byteLength} exceeds max webtransport datagram payload ${maxBytes}`,
    );
  }
  throw new Error(`golem-js: reliable datagram size ${bytes.byteLength} exceeds max ${maxBytes}`);
}

export class DatagramLaneAdapter implements UnreliableMessageChannel, ReliableUnorderedMessageChannel, ReliableOrderedMessageChannel {
  readonly maxDatagramBytes: number;
  private _send: (bytes: Uint8Array) => void;

  constructor(maxDatagramBytes: number, send: (bytes: Uint8Array) => void) {
    this.maxDatagramBytes = maxDatagramBytes;
    this._send = send;
  }

  send(bytes: Uint8Array): void {
    this._send(bytes);
  }
}

interface DatagramPacket {
  packetSeq: number;
  ackSeq: number;
  ackMask: AckMask;
  flags: number;
  lane?: DatagramLane;
  messageID?: number;
  orderedSeq?: number;
  stateToken?: bigint;
  payload?: Uint8Array;
}

interface PendingReliableMessage {
  lane: DatagramLane;
  messageID: number;
  orderedSeq?: number;
  payload: Uint8Array;
  queuedAt: number;
  nextSendAt: number;
  attempts: number;
  inFlight: boolean;
  lastPacketSeq: number;
}

function emptyAckMask(): AckMask {
  return [0, 0, 0, 0];
}

function cloneAckMask(mask: AckMask): AckMask {
  return [mask[0] >>> 0, mask[1] >>> 0, mask[2] >>> 0, mask[3] >>> 0];
}

function setAckMaskBit(mask: AckMask, bit: number): void {
  if (bit < 0 || bit >= datagramPacketAckWindow) {
    return;
  }
  const word = Math.floor(bit / 32);
  const shift = bit % 32;
  mask[word] = (mask[word] | ((1 << shift) >>> 0)) >>> 0;
}

function hasAckMaskBit(mask: AckMask, bit: number): boolean {
  if (bit < 0 || bit >= datagramPacketAckWindow) {
    return false;
  }
  const word = Math.floor(bit / 32);
  const shift = bit % 32;
  return (mask[word] & ((1 << shift) >>> 0)) !== 0;
}

function shiftAckMaskLeft(mask: AckMask, bits: number): AckMask {
  if (bits <= 0) {
    return cloneAckMask(mask);
  }
  if (bits >= datagramPacketAckWindow) {
    return emptyAckMask();
  }
  const wordShift = Math.floor(bits / 32);
  const bitShift = bits % 32;
  const shifted = emptyAckMask();
  for (let i = datagramAckMaskWordCount - 1; i >= 0; i--) {
    const src = i - wordShift;
    if (src < 0) {
      continue;
    }
    shifted[i] = (mask[src] << bitShift) >>> 0;
    if (bitShift > 0 && src > 0) {
      shifted[i] = (shifted[i] | (mask[src - 1] >>> (32 - bitShift))) >>> 0;
    }
  }
  return shifted;
}

class SequenceWindow {
  init = false;
  latest = 0;
  mask: AckMask = emptyAckMask();

  behind(seq: number): boolean {
    return this.init && seqGreater(this.latest, seq);
  }

  accept(seq: number): boolean {
    if (!this.init) {
      this.init = true;
      this.latest = seq;
      this.mask = emptyAckMask();
      return true;
    }
    if (seq === this.latest) {
      return false;
    }
    if (seqGreater(seq, this.latest)) {
      const delta = seqDistance(this.latest, seq);
      if (delta > datagramPacketAckWindow) {
        this.mask = emptyAckMask();
      } else {
        this.mask = shiftAckMaskLeft(this.mask, delta);
        setAckMaskBit(this.mask, delta - 1);
      }
      this.latest = seq;
      return true;
    }
    const delta = seqDistance(seq, this.latest);
    if (delta === 0 || delta > datagramPacketAckWindow) {
      return false;
    }
    if (hasAckMaskBit(this.mask, delta - 1)) {
      return false;
    }
    setAckMaskBit(this.mask, delta - 1);
    return true;
  }
}

class OrderedReceiveBuffer {
  nextSeq = 0;
  gapSince = 0;
  pending = new Map<number, Uint8Array>();

  accept(seq: number, payload: Uint8Array, now: number): Uint8Array[] {
    if (seq === this.nextSeq) {
      const deliveries = [payload];
      this.nextSeq = uint16(this.nextSeq + 1);
      while (this.pending.has(this.nextSeq)) {
        deliveries.push(this.pending.get(this.nextSeq)!);
        this.pending.delete(this.nextSeq);
        this.nextSeq = uint16(this.nextSeq + 1);
      }
      if (this.pending.size === 0) {
        this.gapSince = 0;
      }
      return deliveries;
    }
    if (seqGreater(seq, this.nextSeq)) {
      if (!this.pending.has(seq)) {
        this.pending.set(seq, payload);
        if (this.gapSince === 0) {
          this.gapSince = now;
        }
      }
    }
    return [];
  }

  expired(now: number): boolean {
    return this.gapSince !== 0 && now - this.gapSince > datagramReliableOrderedGapTimeoutMs;
  }
}

function uint16(v: number): number {
  return v & 0xffff;
}

function seqGreater(a: number, b: number): boolean {
  if (a === b) {
    return false;
  }
  return ((a > b && a - b <= 0x8000) || (a < b && b - a > 0x8000));
}

function seqDistance(older: number, newer: number): number {
  return uint16(newer - older);
}

function reliableRetryDelay(attempts: number): number {
  let delay = datagramReliableRetryBaseDelayMs;
  for (let i = 1; i < attempts; i++) {
    delay *= 2;
    if (delay >= datagramReliableRetryMaxDelayMs) {
      return datagramReliableRetryMaxDelayMs;
    }
  }
  return Math.min(delay, datagramReliableRetryMaxDelayMs);
}

function packetAckState(packetSeq: number, ackSeq: number, ackMask: AckMask): "pending" | "delivered" | "lost" {
  if (packetSeq === ackSeq) {
    return "delivered";
  }
  if (!seqGreater(ackSeq, packetSeq)) {
    return "pending";
  }
  const delta = seqDistance(packetSeq, ackSeq);
  if (delta === 0) {
    return "pending";
  }
  if (delta > datagramPacketAckWindow) {
    return "lost";
  }
  return hasAckMaskBit(ackMask, delta - 1) ? "delivered" : "lost";
}

function encodeDatagramPacket(packet: DatagramPacket): Uint8Array {
  let size = datagramPacketHeaderBytes;
  if ((packet.flags & datagramFlagAckOnly) === 0) {
    size += datagramLaneHeaderBytes;
    if (packet.lane === datagramLaneReliableUnordered) {
      size += datagramReliableMessageIDBytes;
    } else if (packet.lane === datagramLaneReliableOrdered) {
      size += datagramReliableMessageIDBytes + datagramReliableOrderedSequenceBytes;
    } else if (packet.lane === datagramLaneEventualState) {
      size += datagramEventualStateTokenBytes;
    }
    size += packet.payload?.byteLength ?? 0;
  }
  if (size > maxWebTransportDatagramBytes) {
    throw new Error(`golem-js: datagram packet size ${size} exceeds max webtransport datagram ${maxWebTransportDatagramBytes}`);
  }
  const out = new Uint8Array(size);
  const view = new DataView(out.buffer, out.byteOffset, out.byteLength);
  view.setUint16(0, packet.packetSeq, false);
  view.setUint16(2, packet.ackSeq, false);
  for (let i = 0; i < datagramAckMaskWordCount; i++) {
    view.setUint32(4 + i * datagramAckMaskWordBytes, packet.ackMask[i] >>> 0, false);
  }
  view.setUint8(datagramPacketHeaderBytes - 1, packet.flags);
  if ((packet.flags & datagramFlagAckOnly) !== 0) {
    return out;
  }
  let offset = datagramPacketHeaderBytes;
  view.setUint8(offset, packet.lane!);
  offset += 1;
  if (packet.lane === datagramLaneReliableUnordered) {
    view.setUint16(offset, packet.messageID!, false);
    offset += 2;
  } else if (packet.lane === datagramLaneReliableOrdered) {
    view.setUint16(offset, packet.messageID!, false);
    offset += 2;
    view.setUint16(offset, packet.orderedSeq!, false);
    offset += 2;
  } else if (packet.lane === datagramLaneEventualState) {
    view.setBigUint64(offset, packet.stateToken!, false);
    offset += datagramEventualStateTokenBytes;
  }
  if (packet.payload) {
    out.set(packet.payload, offset);
  }
  return out;
}

function decodeDatagramPacket(bytes: Uint8Array): DatagramPacket {
  if (bytes.byteLength < datagramPacketHeaderBytes) {
    throw new Error("golem-js: datagram packet too small");
  }
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const packet: DatagramPacket = {
    packetSeq: view.getUint16(0, false),
    ackSeq: view.getUint16(2, false),
    ackMask: emptyAckMask(),
    flags: view.getUint8(datagramPacketHeaderBytes - 1),
  };
  for (let i = 0; i < datagramAckMaskWordCount; i++) {
    packet.ackMask[i] = view.getUint32(4 + i * datagramAckMaskWordBytes, false);
  }
  if ((packet.flags & datagramFlagAckOnly) !== 0) {
    return packet;
  }
  let offset = datagramPacketHeaderBytes;
  packet.lane = view.getUint8(offset) as DatagramLane;
  offset += 1;
  if (
    packet.lane !== datagramLaneUnreliable &&
    packet.lane !== datagramLaneReliableUnordered &&
    packet.lane !== datagramLaneReliableOrdered &&
    packet.lane !== datagramLaneEventualState
  ) {
    throw new Error(`golem-js: unknown datagram lane ${packet.lane}`);
  }
  if (packet.lane === datagramLaneReliableUnordered) {
    packet.messageID = view.getUint16(offset, false);
    offset += 2;
  } else if (packet.lane === datagramLaneReliableOrdered) {
    packet.messageID = view.getUint16(offset, false);
    offset += 2;
    packet.orderedSeq = view.getUint16(offset, false);
    offset += 2;
  } else if (packet.lane === datagramLaneEventualState) {
    packet.stateToken = view.getBigUint64(offset, false);
    offset += datagramEventualStateTokenBytes;
  }
  packet.payload = bytes.slice(offset);
  return packet;
}

class WebTransportDatagramProtocol {
  private _writer: WritableStreamDefaultWriter<Uint8Array>;
  private _onClose: (info: DisconnectInfo) => void;
  private _ackIntervalMs: number;
  private _recvPackets = new SequenceWindow();
  private _recvReliable = new SequenceWindow();
  private _peerPackets = new SequenceWindow();
  private _orderedRecv = new OrderedReceiveBuffer();
  private _pendingOrdered: PendingReliableMessage[] = [];
  private _pendingUnordered: PendingReliableMessage[] = [];
  private _nextPacketSeq = 0;
  private _nextMessageID = 0;
  private _nextOrderedSeq = 0;
  private _ackDirty = false;
  private _ackDueAt = 0;
  private _scheduler: ReturnType<typeof setInterval> | null = null;
  private _writeQueue: Promise<void> = Promise.resolve();
  private _closed = false;
  private _unreliableMessage?: (bytes: Uint8Array) => void;
  private _reliableUnorderedMessage?: (bytes: Uint8Array) => void;
  private _reliableOrderedMessage?: (bytes: Uint8Array) => void;
  private _eventualStateMessage?: (bytes: Uint8Array) => void;
  private _beforeAck?: () => void;

  readonly unreliable = new DatagramLaneAdapter(maxUnreliableDatagramPayloadBytes, (bytes) => {
    assertLanePayload(datagramLaneUnreliable, bytes);
    this._sendImmediate({
      lane: datagramLaneUnreliable,
      payload: bytes,
    });
  });

  readonly reliableUnordered = new DatagramLaneAdapter(
    maxReliableUnorderedDatagramPayloadBytes,
    (bytes) => this._enqueueReliable(datagramLaneReliableUnordered, bytes),
  );

  readonly reliableOrdered = new DatagramLaneAdapter(
    maxReliableOrderedDatagramPayloadBytes,
    (bytes) => this._enqueueReliable(datagramLaneReliableOrdered, bytes),
  );

  constructor(
    writer: WritableStreamDefaultWriter<Uint8Array>,
    onClose: (info: DisconnectInfo) => void,
    ackIntervalMs = datagramAckCoalesceDelayMs,
    beforeAck?: () => void,
  ) {
    this._writer = writer;
    this._onClose = onClose;
    this._beforeAck = beforeAck;
    this._ackIntervalMs = Math.max(0, ackIntervalMs === 0 ? datagramAckCoalesceDelayMs : ackIntervalMs);
    this._scheduler = setInterval(() => this._tick(), datagramSchedulerIntervalMs);
  }

  close(): void {
    if (this._scheduler) {
      clearInterval(this._scheduler);
      this._scheduler = null;
    }
    this._closed = true;
  }

  onUnreliableMessage(fn: (bytes: Uint8Array) => void): void {
    this._unreliableMessage = fn;
  }

  onReliableUnorderedMessage(fn: (bytes: Uint8Array) => void): void {
    this._reliableUnorderedMessage = fn;
  }

  onReliableOrderedMessage(fn: (bytes: Uint8Array) => void): void {
    this._reliableOrderedMessage = fn;
  }

  onEventualStateMessage(fn: (bytes: Uint8Array) => void): void {
    this._eventualStateMessage = fn;
  }

  handleIncoming(bytes: Uint8Array): void {
    const now = Date.now();
    const packet = decodeDatagramPacket(bytes);
    this._applyPeerAcks(packet.ackSeq, packet.ackMask, now);
    if ((packet.flags & datagramFlagAckOnly) !== 0) {
      return;
    }
    // Entity state rejects frames older than the last one applied, so acknowledging a late state packet would lose
    // the changes only it carries. Left unacknowledged, the server resends what is still missing.
    if (packet.lane === datagramLaneEventualState && this._recvPackets.behind(packet.packetSeq)) {
      return;
    }
    // The packet is recorded for acknowledgement before its record is delivered, but this method runs in one turn of
    // the event loop: an ACK can only leave once delivery has begun (from inside it) or after it, so a server that saw
    // the ACK knows the record was handed on ahead of any frame it sends later (Server.PrepareSpaceChange relies on it).
    // In the transport worker "handed on" means queued, in order, for the main thread: beforeAck posts every queued
    // record before any packet or stream frame can carry an ACK.
    const accepted = this._recvPackets.accept(packet.packetSeq);
    if (accepted && !this._ackDirty) {
      // Preserve the first pending deadline even while packets keep arriving.
      this._ackDirty = true;
      this._ackDueAt = now + this._ackIntervalMs;
    }
    if (!accepted) {
      return;
    }
    switch (packet.lane) {
      case datagramLaneUnreliable:
        this._unreliableMessage?.(packet.payload!);
        return;
      case datagramLaneReliableUnordered:
        if (!this._recvReliable.accept(packet.messageID!)) {
          return;
        }
        this._reliableUnorderedMessage?.(packet.payload!);
        return;
      case datagramLaneReliableOrdered: {
        const deliveries = this._orderedRecv.accept(packet.orderedSeq!, packet.payload!, now);
        for (const delivery of deliveries) {
          this._reliableOrderedMessage?.(delivery);
        }
        return;
      }
      case datagramLaneEventualState:
        this._eventualStateMessage?.(packet.payload!);
        return;
    }
  }

  private _tick(): void {
    if (this._closed) {
      return;
    }
    const now = Date.now();
    if (this._orderedRecv.expired(now)) {
      this._notifyClose({ wasClean: false, error: sanitizedTransportError("reliable ordered datagram gap expired") });
      return;
    }
    if (this._ackDirty && now >= this._ackDueAt) {
      this._sendImmediate({ flags: datagramFlagAckOnly });
    }
    let resendBudget = datagramResendBudgetPerWake;
    const orderedSend = this._sendFromQueue(this._pendingOrdered, now, resendBudget > 0);
    if (orderedSend === "resend") {
      resendBudget--;
    }
    const unorderedSend = this._sendFromQueue(this._pendingUnordered, now, resendBudget > 0);
    if (unorderedSend === "resend") {
      resendBudget--;
    }
  }

  private _sendFromQueue(
    queue: PendingReliableMessage[],
    now: number,
    allowResend: boolean,
  ): "none" | "fresh" | "resend" {
    for (const msg of queue) {
      if (now - msg.queuedAt > datagramReliableMessageTTLms || msg.attempts >= datagramReliableRetryLimit) {
        this._notifyClose({ wasClean: false, error: sanitizedTransportError("reliable datagram delivery stalled") });
        return "none";
      }
      if (msg.inFlight && now < msg.nextSendAt) {
        continue;
      }
      if (msg.inFlight && !allowResend) {
        continue;
      }
      const resend = msg.inFlight;
      this._sendReliable(msg, now);
      return resend ? "resend" : "fresh";
    }
    return "none";
  }

  private _sendReliable(msg: PendingReliableMessage, now: number): void {
    this._sendImmediate({
      lane: msg.lane,
      messageID: msg.messageID,
      orderedSeq: msg.orderedSeq,
      payload: msg.payload,
    });
    msg.inFlight = true;
    msg.lastPacketSeq = uint16(this._nextPacketSeq - 1);
    msg.attempts++;
    msg.nextSendAt = now + reliableRetryDelay(msg.attempts);
  }

  private _enqueueReliable(lane: DatagramLane, bytes: Uint8Array): void {
    assertLanePayload(lane, bytes);
    const msg: PendingReliableMessage = {
      lane,
      messageID: this._nextMessageID,
      orderedSeq: lane === datagramLaneReliableOrdered ? this._nextOrderedSeq : undefined,
      payload: bytes,
      queuedAt: Date.now(),
      nextSendAt: Date.now(),
      attempts: 0,
      inFlight: false,
      lastPacketSeq: 0,
    };
    this._nextMessageID = uint16(this._nextMessageID + 1);
    if (lane === datagramLaneReliableOrdered) {
      this._nextOrderedSeq = uint16(this._nextOrderedSeq + 1);
      this._pendingOrdered.push(msg);
    } else {
      this._pendingUnordered.push(msg);
    }
  }

  private _sendImmediate(packet: Partial<DatagramPacket>): void {
    this._beforeAck?.();
    const encoded = encodeDatagramPacket({
      packetSeq: this._nextPacketSeq,
      ackSeq: this._recvPackets.latest,
      ackMask: cloneAckMask(this._recvPackets.mask),
      flags: packet.flags ?? 0,
      lane: packet.lane,
      messageID: packet.messageID,
      orderedSeq: packet.orderedSeq,
      payload: packet.payload,
    });
    this._nextPacketSeq = uint16(this._nextPacketSeq + 1);
    this._ackDirty = false;
    this._writeQueue = this._writeQueue
      .then(() => this._writer.write(encoded))
      .catch(() => {
        this._notifyClose({ wasClean: false, error: sanitizedTransportError("webtransport datagram write failed") });
      });
  }

  wrapReliablePayloadWithAck(payload: Uint8Array, maxMessageBytes: number): Uint8Array {
    this._beforeAck?.();
    if (!this._ackDirty || payload.byteLength + clientReliableAckControlHeaderBytes > maxMessageBytes) {
      return payload;
    }
    const out = new Uint8Array(clientReliableAckControlHeaderBytes + payload.byteLength);
    out.set(clientReliableAckControlFrame, 0);
    const view = new DataView(out.buffer, out.byteOffset, out.byteLength);
    let offset = clientReliableAckControlFrame.byteLength;
    view.setUint16(offset, this._recvPackets.latest, false);
    offset += 2;
    for (let i = 0; i < datagramAckMaskWordCount; i++) {
      view.setUint32(offset, this._recvPackets.mask[i] >>> 0, false);
      offset += datagramAckMaskWordBytes;
    }
    out.set(payload, offset);
    this._ackDirty = false;
    this._ackDueAt = 0;
    return out;
  }

  private _applyPeerAcks(ackSeq: number, ackMask: AckMask, now: number): void {
    if (!this._peerPackets.init) {
      this._peerPackets.init = true;
      this._peerPackets.latest = ackSeq;
      this._peerPackets.mask = cloneAckMask(ackMask);
    } else if (seqGreater(ackSeq, this._peerPackets.latest) || ackSeq === this._peerPackets.latest) {
      this._peerPackets.latest = ackSeq;
      this._peerPackets.mask = cloneAckMask(ackMask);
    }
    this._pruneQueue(this._pendingOrdered, ackSeq, ackMask, now);
    this._pruneQueue(this._pendingUnordered, ackSeq, ackMask, now);
  }

  private _pruneQueue(queue: PendingReliableMessage[], ackSeq: number, ackMask: AckMask, now: number): void {
    for (let i = queue.length - 1; i >= 0; i--) {
      const msg = queue[i];
      // Queued commands have no packet to acknowledge until their first send.
      if (!msg.inFlight) {
        continue;
      }
      const state = packetAckState(msg.lastPacketSeq, ackSeq, ackMask);
      if (state === "delivered") {
        queue.splice(i, 1);
      } else if (state === "lost") {
        msg.inFlight = false;
        msg.nextSendAt = Math.min(msg.nextSendAt, now);
      }
    }
  }

  private _notifyClose(info: DisconnectInfo): void {
    if (this._closed) {
      return;
    }
    this.close();
    this._onClose(info);
  }
}

/** Optional hooks for hosts that relay a channel (the transport worker). */
export interface WebTransportChannelHooks {
  /** Runs synchronously before any datagram or stream frame that can carry an ACK is built. */
  beforeAck?: () => void;
}

export class WebTransportReliableChannel implements ReliableMessageChannel {
  readonly maxMessageBytes = maxReliableMessageBytes;
  readonly unreliable?: UnreliableMessageChannel;
  readonly reliableUnordered?: ReliableUnorderedMessageChannel;
  readonly reliableOrdered?: ReliableOrderedMessageChannel;
  private _transport: WebTransport;
  private _writer?: WritableStreamDefaultWriter<Uint8Array>;
  private _reader = new ReliableFrameReader();
  private _datagramProtocol?: WebTransportDatagramProtocol;
  private _onOpen?: () => void;
  private _onMessage?: (bytes: Uint8Array) => void;
  private _onUnreliableStateMessage?: (bytes: Uint8Array) => void;
  private _onClose?: (info: DisconnectInfo) => void;
  private _connected = false;
  private _writeQueue: Promise<void> = Promise.resolve();
  private _closedNotified = false;
  private _closePromise?: Promise<void>;
  private _redactedUrl: string;
  private _logFailures: boolean;

  constructor(
    options: WebTransportConnectOptions,
    logFailures = true,
    hooks: WebTransportChannelHooks = {},
  ) {
    this._logFailures = logFailures;
    this._redactedUrl = redactURL(options.url);
    const serverCertificateHashes = options.serverCertificateHashes?.map(normalizeCertificateHash);
    let transport: WebTransport;
    try {
      transport = new WebTransport(options.url, {
        serverCertificateHashes,
      });
    } catch (error) {
      throw sanitizedTransportError("webtransport connection setup failed", error);
    }
    this._transport = transport;
    const datagramWriter = transport.datagrams.writable.getWriter();
    this._datagramProtocol = new WebTransportDatagramProtocol(
      datagramWriter,
      (info) => this._notifyClose(info),
      options.eventualAckIntervalMs,
      hooks.beforeAck,
    );
    this.unreliable = this._datagramProtocol.unreliable;
    this.reliableUnordered = this._datagramProtocol.reliableUnordered;
    this.reliableOrdered = this._datagramProtocol.reliableOrdered;
    void this._init();
  }

  get connected(): boolean {
    return this._connected;
  }

  close(): Promise<void> {
    if (this._closePromise) {
      return this._closePromise;
    }
    this._closePromise = this._closeGracefully();
    return this._closePromise;
  }

  private async _closeGracefully(): Promise<void> {
    this._connected = false;
    this._datagramProtocol?.close();
    const closeTransport = () => {
      try {
        this._transport.close({ closeCode: 0, reason: "client disconnect" });
      } catch {
        if (this._logFailures) {
          console.warn("golem-js: webtransport close failed");
        }
      }
    };
    if (this._writer) {
      const frame = writeReliableFrame(clientCloseControlFrame);
      this._writeQueue = this._writeQueue
        .then(async () => {
          await this._writer?.write(frame);
        })
        .catch(() => {
          if (this._logFailures) {
            console.warn("golem-js: webtransport close frame write failed");
          }
        });
      await waitForSettlement(
        this._writeQueue,
        webTransportCloseFrameTimeoutMs,
      );
    }
    closeTransport();
    await waitForSettlement(
      Promise.resolve(this._transport.closed).then(
        () => undefined,
        () => undefined,
      ),
      webTransportCloseCompletionTimeoutMs,
    );
  }

  send(bytes: Uint8Array): void {
    if (!this._writer) {
      return;
    }
    const payload = this._datagramProtocol?.wrapReliablePayloadWithAck(bytes, this.maxMessageBytes) ?? bytes;
    const frame = writeReliableFrame(payload);
    this._writeQueue = this._writeQueue
      .then(() => this._writer?.write(frame))
      .catch(() => {
        this._notifyClose({ wasClean: false, error: sanitizedTransportError("webtransport stream write failed") });
      });
  }

  onOpen(fn: () => void): void { this._onOpen = fn; }
  onMessage(fn: (bytes: Uint8Array) => void): void { this._onMessage = fn; }
  onUnreliableStateMessage(fn: (bytes: Uint8Array) => void): void {
    this._onUnreliableStateMessage = fn;
    this._datagramProtocol?.onUnreliableMessage(fn);
  }
  onReliableUnorderedMessage(fn: (bytes: Uint8Array) => void): void {
    this._datagramProtocol?.onReliableUnorderedMessage(fn);
  }
  onReliableOrderedMessage(fn: (bytes: Uint8Array) => void): void {
    this._datagramProtocol?.onReliableOrderedMessage(fn);
  }
  onEventualStateMessage(fn: (bytes: Uint8Array) => void): void {
    this._datagramProtocol?.onEventualStateMessage(fn);
  }
  onClose(fn: (info: DisconnectInfo) => void): void { this._onClose = fn; }

  private async _init(): Promise<void> {
    try {
      await this._transport.ready;
      const stream = await this._transport.createBidirectionalStream();
      this._writer = stream.writable.getWriter();
      this._connected = true;
      this._onOpen?.();
      void this._readStream(stream.readable);
      void this._readDatagrams();
      this._watchClosed();
    } catch (error) {
      if (this._logFailures) {
        console.error(
          `golem-js: webtransport connect failed url=${this._redactedUrl}`,
        );
      }
      this._notifyClose({
        wasClean: false,
        error: sanitizedTransportError("webtransport connect failed", error),
      });
    }
  }

  private async _readStream(readable: ReadableStream<Uint8Array>): Promise<void> {
    const reader = readable.getReader();
    try {
      while (true) {
        const { value, done } = await reader.read();
        if (done) {
          return;
        }
        if (!value) {
          continue;
        }
        for (const frame of this._reader.push(value)) {
          this._onMessage?.(frame);
        }
      }
    } catch {
      this._notifyClose({ wasClean: false, error: sanitizedTransportError("webtransport stream read failed") });
    } finally {
      reader.releaseLock();
    }
  }

  private async _watchClosed(): Promise<void> {
    try {
      const info = await this._transport.closed;
      this._notifyClose({
        code: info?.closeCode,
        reason: info?.reason,
        wasClean: true,
      });
    } catch {
      this._notifyClose({ wasClean: false, error: sanitizedTransportError("webtransport close failed") });
    }
  }

  private async _readDatagrams(): Promise<void> {
    const reader = this._transport.datagrams.readable.getReader();
    try {
      while (true) {
        const { value, done } = await reader.read();
        if (done) {
          return;
        }
        if (!value || !this._datagramProtocol) {
          continue;
        }
        if (this._onUnreliableStateMessage && isReliableBatchPayload(value)) {
          this._onUnreliableStateMessage(value);
          continue;
        }
        try {
          this._datagramProtocol.handleIncoming(value);
        } catch {
          this._onUnreliableStateMessage?.(value);
        }
      }
    } catch {
      this._notifyClose({ wasClean: false, error: sanitizedTransportError("webtransport datagram read failed") });
    } finally {
      reader.releaseLock();
    }
  }

  private _notifyClose(info: DisconnectInfo): void {
    if (this._closedNotified) {
      return;
    }
    this._closedNotified = true;
    this._connected = false;
    this._datagramProtocol?.close();
    const safeInfo = sanitizeDisconnectInfo("webtransport", info);
    if (this._logFailures) {
      logDisconnect("webtransport", safeInfo);
    }
    this._onClose?.(safeInfo);
  }
}
