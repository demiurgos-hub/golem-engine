export { PbWriter, PbReader } from "./codec.js";
export {
  GameClient,
  createChannel,
  unwrapServerMessage,
  type GameClientOptions,
  type GameClientConnectionState,
  type ConnectInput,
  type ConnectOptions,
  type ConnectOptionsResolver,
  type ConnectPlan,
  type DisconnectInfo,
  type EntityManagerLike,
  type EntityLifecycle,
  type WorldManagerLike,
  type EventManagerLike,
  type ReliableMessageChannel,
  type ReliableOrderedMessageChannel,
  type ReliableUnorderedMessageChannel,
  type RealtimeEndpoint,
  type ServerMessage,
  type TransportKind,
  type UnreliableMessageChannel,
  type WebTransportCertificateHash,
  type WebTransportConnectOptions,
} from "./client.js";
export {
  fetchRealtimeConfig,
  connectPlanFromRealtimeConfig,
  connectOptionsFromRealtimeConfig,
  withQueryParam,
  withQuery,
  readBoundedText,
  type RealtimeConfig,
  type FetchRealtimeConfigOptions,
  type ConnectOption,
} from "./bootstrap.js";

export { GolemConnectionLifecycle, type GolemConnectionConfig, type GolemConnectionStatus, type GolemConnectionSnapshot } from "./connection.js";

export { MovementFrame, MovementSample, MovementInterpolator, PlaybackClock } from "./interpolation.js";
export { ServerTickClock } from "./server_clock.js";

export { combineUnsubscribers, type Unsubscribe } from "./subscriptions.js";

export {
  configureTransportWorker,
  type TransportWorkerConfig,
  type TransportWorkerLike,
} from "./worker_webtransport_channel.js";
