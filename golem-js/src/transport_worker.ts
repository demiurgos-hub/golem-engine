// Dedicated worker entry: hosts the WebTransport channel off the main thread.
import type { TransportWorkerPort } from "./transport_worker_protocol.js";
import { runTransportWorkerHost } from "./transport_worker_host.js";

runTransportWorkerHost(globalThis as unknown as TransportWorkerPort);
