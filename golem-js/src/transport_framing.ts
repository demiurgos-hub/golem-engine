// Reliable stream framing shared by GameClient, the WebSocket channel and the
// WebTransport channel (also loaded by the transport worker).

export const maxReliableMessageBytes = 256 * 1024;

export const clientCloseControlFrame = new Uint8Array([0x00, 0x4f, 0x47, 0x53, 0x01]);

export function waitForSettlement(
  promise: Promise<unknown>,
  timeoutMs: number,
): Promise<void> {
  return new Promise((resolve) => {
    let settled = false;
    const finish = () => {
      if (settled) {
        return;
      }
      settled = true;
      clearTimeout(timeout);
      resolve();
    };
    const timeout = setTimeout(finish, timeoutMs);
    void promise.then(finish, finish);
  });
}

/** Throw synchronously when one reliable stream message exceeds the frame cap. */
export function assertReliableMessageSize(byteLength: number): void {
  if (byteLength > maxReliableMessageBytes) {
    throw new Error(
      `golem-js: reliable message size ${byteLength} exceeds max reliable message ${maxReliableMessageBytes}`,
    );
  }
}

export function writeReliableFrame(frame: Uint8Array): Uint8Array {
  assertReliableMessageSize(frame.byteLength);
  const out = new Uint8Array(4 + frame.byteLength);
  const view = new DataView(out.buffer, out.byteOffset, out.byteLength);
  view.setUint32(0, frame.byteLength, false);
  out.set(frame, 4);
  return out;
}

export function scanReliableFrames(bytes: Uint8Array): { frames: Uint8Array[]; consumed: number } {
  const frames: Uint8Array[] = [];
  let offset = 0;
  while (bytes.byteLength - offset >= 4) {
    const view = new DataView(bytes.buffer, bytes.byteOffset + offset, 4);
    const frameLen = view.getUint32(0, false);
    if (frameLen > maxReliableMessageBytes) {
      throw new Error(
        `golem-js: reliable frame length ${frameLen} exceeds max reliable message ${maxReliableMessageBytes}`,
      );
    }
    if (bytes.byteLength - offset - 4 < frameLen) {
      break;
    }
    frames.push(bytes.slice(offset + 4, offset + 4 + frameLen));
    offset += 4 + frameLen;
  }
  return { frames, consumed: offset };
}

export function decodeReliableBatchPayload(bytes: Uint8Array): Uint8Array[] {
  const { frames, consumed } = scanReliableFrames(bytes);
  if (consumed !== bytes.byteLength) {
    throw new Error("golem-js: incomplete reliable batch payload");
  }
  return frames;
}

export function isReliableBatchPayload(bytes: Uint8Array): boolean {
  if (bytes.byteLength === 0) {
    return false;
  }
  try {
    decodeReliableBatchPayload(bytes);
    return true;
  } catch {
    return false;
  }
}

export class ReliableFrameReader {
  private _buffer = new Uint8Array(0);

  push(chunk: Uint8Array): Uint8Array[] {
    if (chunk.byteLength === 0) {
      return [];
    }
    const merged = new Uint8Array(this._buffer.byteLength + chunk.byteLength);
    merged.set(this._buffer, 0);
    merged.set(chunk, this._buffer.byteLength);
    this._buffer = merged;

    const { frames, consumed } = scanReliableFrames(this._buffer);
    this._buffer = this._buffer.slice(consumed);
    return frames;
  }
}
