import { vi } from 'vitest';
import { Writer } from '../protocol/codec';
import { decodeMessage, type Message } from '../protocol/messages';

function frame(tag: number, body: Writer) {
  return new Writer().tag(1, 0).varint(1).tag(tag, 2).bytes(body.finish()).finish().buffer;
}

function entity(id: bigint, { space = 0, y = 0 } = {}) {
  const state = new Writer().tag(4, 0).varint(5).tag(1000, 0).varint(9007199254740993n);
  if (y) state.tag(3, 0).varint(y);
  return new Writer().tag(1, 0).varint(id).tag(2, 0).varint(1).tag(3, 2).bytes(state.finish())
    .tag(4, 0).varint(space).finish();
}

/** Drive the real browser codec, stores and target refresh loop without a network server. */
export class InspectorHub {
  targets = ['one'];
  project = 'Mines';
  connected = true;
  sent: Message[] = [];
  socket!: WebSocket;
  target = 'one';
  seq = 0;

  install() {
    const hub = this;
    const fetch = window.fetch;
    vi.stubGlobal('fetch', (url: string, init?: RequestInit) => {
      if (url.endsWith('/auth/session')) return Promise.resolve(Response.json({ authDisabled: true }));
      if (url.endsWith('/api/targets')) return Promise.resolve(Response.json({
        targets: this.targets.map((targetId) => ({
          targetId, labels: { project: this.project }, connected: this.connected, ready: true, entityCount: 1, viewerCount: 1,
        })),
      }));
      return fetch(url, init);
    });
    vi.stubGlobal('WebSocket', class {
      static OPEN = 1;
      readyState = 1;
      constructor() {
        const socket = this as unknown as WebSocket;
        hub.socket = socket;
        queueMicrotask(() => socket.onopen?.(new Event('open')));
      }
      send(data: Uint8Array) {
        const message = decodeMessage(data)!;
        hub.sent.push(message);
        if (message.type === 'subscribe') hub.target = message.targetId;
      }
      close() { this.readyState = 3; }
    });
  }

  get subscriptions() {
    return this.sent.filter((m) => m.type === 'subscribe').map((m) => m.targetId);
  }

  send(tag: number, body: Writer) {
    this.socket.onmessage?.(new MessageEvent('message', { data: frame(tag, body) }));
  }

  targetHeader() {
    return new Writer().tag(1, 2).string(this.target);
  }

  header() {
    return this.targetHeader().tag(2, 0).varint(1);
  }

  schema(registration = 1, project = this.project, variable = 'hp') {
    const position = new Writer().tag(1, 2).string('pos_y').tag(2, 0).varint(3)
      .tag(7, 2).string('int32').tag(9, 2).string('position');
    const field = new Writer().tag(1, 2).string(variable).tag(2, 0).varint(4)
      .tag(7, 2).string('int32').tag(9, 2).string('variable');
    const actor = new Writer().tag(1, 2).string('Actor').tag(2, 0).varint(1).tag(3, 0).varint(2)
      .tag(5, 2).bytes(position.finish()).tag(5, 2).bytes(field.finish());
    const schema = new Writer().tag(2, 0).varint(2).tag(4, 2).bytes(actor.finish());
    const body = this.targetHeader().tag(2, 2).bytes(schema.finish());
    if (registration) body.tag(3, 0).varint(registration).tag(4, 2).string(project);
    this.send(40, body);
  }

  status(connected: boolean) {
    this.connected = connected;
    this.send(41, this.header().tag(4, 0).varint(1).tag(5, 0).varint(Number(connected)));
  }

  resync(reason: string) {
    this.send(42, this.header().tag(3, 2).string(reason));
  }

  snapshot(ids: bigint[] = [1042n], { connected = true, y = new Map<bigint, number>() } = {}) {
    this.send(12, this.header().tag(3, 0).varint(++this.seq).tag(5, 0).varint(ids.length));
    const chunk = this.header().tag(3, 0).varint(++this.seq);
    for (const id of ids) chunk.tag(4, 2).bytes(entity(id, { y: y.get(id) }));
    this.send(13, chunk);
    this.send(14, this.header().tag(3, 0).varint(++this.seq));
    this.status(connected);
  }

  batch(spawn: bigint[], remove: bigint[], moves: [bigint, number][] = []) {
    const body = this.header().tag(3, 0).varint(++this.seq);
    for (const id of spawn) body.tag(5, 2).bytes(entity(id));
    for (const id of remove) body.tag(7, 2).bytes(new Writer().tag(1, 0).varint(id).finish());
    for (const [id, space] of moves) {
      body.tag(8, 2).bytes(new Writer().tag(1, 0).varint(id).tag(2, 0).varint(space).finish());
    }
    this.send(15, body);
  }
}
