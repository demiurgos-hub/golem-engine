import type { DisconnectInfo } from "./client.js";
import { sanitizeCredentialText } from "./credential_sanitization.js";

export class SanitizedTransportError extends Error {
  readonly httpStatus?: number;

  constructor(message: string, httpStatus?: number) {
    super(message);
    this.httpStatus = httpStatus;
  }
}

export function reportedHTTPStatus(value: unknown, depth = 0): number | undefined {
  if (depth > 3 || value == null) {
    return undefined;
  }
  if (typeof value === "string") {
    const match = value.match(
      /\b(?:http(?:\/[0-9.]+)?|status(?:\s+code)?|response(?:\s+(?:status|code))?|responded(?:\s+with)?)\s*[:=]?\s*(401|403|426)\b/i,
    );
    return match ? Number(match[1]) : undefined;
  }
  if (typeof value !== "object") {
    return undefined;
  }
  const record = value as Record<string, unknown>;
  for (const key of ["httpStatus", "status", "statusCode", "closeCode", "code"]) {
    const candidate = record[key];
    const status = typeof candidate === "number"
      ? candidate
      : typeof candidate === "string" && /^\d{3}$/.test(candidate)
        ? Number(candidate)
        : undefined;
    if (status === 401 || status === 403 || status === 426) {
      return status;
    }
  }
  for (const key of ["message", "reason", "cause", "error"]) {
    const status = reportedHTTPStatus(record[key], depth + 1);
    if (status !== undefined) {
      return status;
    }
  }
  return undefined;
}

export function isTerminalPreOpenFailure(value: unknown): boolean {
  return reportedHTTPStatus(value) !== undefined;
}

export function sanitizedTransportError(message: string, source?: unknown): Error {
  return new SanitizedTransportError(
    `golem-js: ${message}`,
    reportedHTTPStatus(source),
  );
}

export function sanitizeDisconnectReason(reason: string | undefined): string | undefined {
  return reason == null || reason === ""
    ? reason
    : sanitizeCredentialText(reason);
}

export function sanitizeDisconnectInfo(transport: string, info: DisconnectInfo): DisconnectInfo {
  const reason = sanitizeDisconnectReason(info.reason);
  if (
    (info.error == null || info.error instanceof SanitizedTransportError) &&
    reason === info.reason
  ) {
    return info;
  }
  return {
    ...info,
    reason,
    error: info.error == null || info.error instanceof SanitizedTransportError
      ? info.error
      : sanitizedTransportError(`${transport} transport failed`, info.error),
  };
}

export function logDisconnect(transport: string, info: DisconnectInfo): void {
  if (info.wasClean && info.error == null) {
    const code = info.code != null ? ` code=${info.code}` : "";
    const reason = info.reason ? ` reason=${info.reason}` : "";
    console.warn(`golem-js: disconnected transport=${transport} was_clean=true${code}${reason}`);
    return;
  }
  const error = info.error instanceof Error ? info.error.message : String(info.error ?? "");
  const code = info.code != null ? ` code=${info.code}` : "";
  const reason = info.reason ? ` reason=${info.reason}` : "";
  console.error(`golem-js: disconnected transport=${transport} was_clean=false${code}${reason} error=${error}`);
}

/** Structured-clone form of DisconnectInfo for crossing the transport worker boundary. */
export interface WireDisconnectInfo {
  wasClean: boolean;
  code?: number;
  reason?: string;
  error?: { message: string; httpStatus?: number };
}

/** Convert already sanitized close data into plain data; Error subclasses do not survive postMessage. */
export function toWireDisconnect(info: DisconnectInfo): WireDisconnectInfo {
  const wire: WireDisconnectInfo = { wasClean: info.wasClean };
  if ("code" in info) wire.code = info.code;
  if ("reason" in info) wire.reason = info.reason;
  if (info.error != null) {
    const error = info.error;
    wire.error = {
      message: error instanceof Error ? error.message : String(error),
      httpStatus: error instanceof SanitizedTransportError
        ? error.httpStatus
        : reportedHTTPStatus(error),
    };
  }
  return wire;
}

/** Rebuild close data on the main thread, restoring the sanitized error class and its HTTP status. */
export function fromWireDisconnect(wire: WireDisconnectInfo): DisconnectInfo {
  const info: DisconnectInfo = { wasClean: wire.wasClean };
  if ("code" in wire) info.code = wire.code;
  if ("reason" in wire) info.reason = wire.reason;
  if (wire.error != null) {
    info.error = new SanitizedTransportError(wire.error.message, wire.error.httpStatus);
  }
  return info;
}
