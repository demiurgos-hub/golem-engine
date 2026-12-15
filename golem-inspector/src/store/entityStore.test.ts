import { describe, expect, it } from 'vitest';
import { Writer } from '../protocol/codec';
import { decodeMessage, ObserveState, type Message, type Schema } from '../protocol/messages';
import { createEntityStore, isSnapshotReady } from './entityStore';
import { fullState } from '../lib/export';

const schema: Schema = {
  fingerprint: 'f',
  dimensions: 2,
  removedTag: 3,
  types: [],
  entities: [
    {
      name: 'Actor',
      stateTag: 1,
      deltaTag: 2,
      global: false,
      is3d: false,
      fields: [
        { name: 'entity_id', tag: 1, bit: -1, sync: '', ownerOnly: false, kind: 0, type: 'int64', keyType: '', role: 'identity' },
        { name: 'pos_x', tag: 2, bit: 0, sync: '', ownerOnly: false, kind: 0, type: 'float', keyType: '', role: 'position' },
        { name: 'pos_y', tag: 3, bit: 1, sync: '', ownerOnly: false, kind: 0, type: 'float', keyType: '', role: 'position' },
        { name: 'hp', tag: 4, bit: 2, sync: 'tick', ownerOnly: false, kind: 0, type: 'int32', keyType: '', role: 'variable' },
      ],
    },
  ],
};

function f32(v: number): Uint8Array {
  const b = new Uint8Array(4);
  new DataView(b.buffer).setFloat32(0, v, true);
  return b;
}

function state(id: number, x: number, hp: number): Uint8Array {
  const w = new Writer().tag(1, 0).varint(id).tag(2, 5);
  const bytes = [...w.finish(), ...f32(x), ...new Writer().tag(4, 0).varint(hp).finish()];
  return Uint8Array.from(bytes);
}

function xDelta(id: number, x: number): Uint8Array {
  return Uint8Array.from([...new Writer().tag(1, 0).varint(id).tag(2, 5).finish(), ...f32(x)]);
}

const T = 'cave-1';

function snapshot(epoch: number, beginSeq: number, ids: number[]): Message[] {
  return [
    { type: 'targetSchema', targetId: T, schema },
    { type: 'snapshotBegin', targetId: T, epoch, seq: beginSeq, tick: 10, entityCount: ids.length },
    { type: 'snapshotChunk', targetId: T, epoch, seq: beginSeq + 1, entities: ids.map((id) => ({ id: BigInt(id), typeTag: 1, state: state(id, id, 5) })) },
    { type: 'snapshotEnd', targetId: T, epoch, seq: beginSeq + 2 },
  ];
}

function storeFor(target = T) {
  const store = createEntityStore();
  store.setTarget(target);
  return store;
}

describe('entityStore', () => {
  it('distinguishes overlapping registrations even when the replacement notice was lost', () => {
    const store = storeFor();
    const recover = (registrationId: bigint, project?: string) => {
      store.apply({ type: 'resyncRequired', targetId: T, epoch: 1, reason: 'slow_consumer' });
      store.apply({ type: 'targetSchema', targetId: T, schema, registrationId, project });
      snapshot(1, 1, [1]).slice(1).forEach(store.apply);
    };
    recover(1n, 'Old');
    const session = store.getState().session;
    recover(1n, 'Old');
    expect(store.getState()).toMatchObject({ session, project: 'Old' });
    recover(2n);
    expect(store.getState()).toMatchObject({ session: session + 1, project: '' });
    recover(2n);
    expect(store.getState().session).toBe(session + 1);
  });

  it('publishes the schema with its snapshot in both registration orders', () => {
    for (const legacy of [false, true]) {
      const store = storeFor();
      snapshot(1, 1, [1]).forEach(store.apply);
      const original = store.getState();
      const changed = structuredClone(schema);
      changed.entities[0]!.fields[3]!.name = 'temperature';
      const announce = () => store.apply({ type: 'targetSchema', targetId: T, schema: changed, registrationId: legacy ? undefined : 2n });
      const replace = () => store.apply({ type: 'resyncRequired', targetId: T, epoch: 1, reason: 'agent_replaced' });
      if (legacy) announce(); else replace();
      expect(isSnapshotReady(store.getState())).toBe(false);
      expect(store.getState().entities.size).toBe(0);
      if (legacy) replace(); else announce();
      const [, begin, chunk, end] = snapshot(1, 1, [1]);
      store.apply(begin!);
      store.apply(chunk!);
      expect(store.getState().schema).toBeNull();
      store.apply(end!);
      const current = store.getState();
      expect(current.session).toBe(original.session + 1);
      expect(isSnapshotReady(current)).toBe(true);
      expect(fullState(original.entities.get(1n)!, original.schema!).variables).toEqual({ hp: 5 });
      expect(fullState(current.entities.get(1n)!, current.schema!).variables).toEqual({ temperature: 5 });
    }
  });

  it('rejects a partial, superseded or mismatched snapshot and recovers without another schema', () => {
    const store = storeFor();
    const [announce, begin, chunk, end] = snapshot(1, 1, [1]);
    store.apply(announce!);
    store.apply(begin!);
    store.apply({ type: 'snapshotChunk', targetId: T, epoch: 1, seq: 2, entities: [] });
    store.apply(end!);
    expect(store.getState().resyncReason).toBe('snapshot_entity_count_mismatch');
    store.apply(begin!);
    store.apply(chunk!);
    store.apply(announce!);
    store.apply(end!);
    expect(store.getState().resyncReason).toBe('snapshot_end_without_begin');
    store.apply(begin!);
    store.apply(chunk!);
    store.apply({ type: 'snapshotEnd', targetId: T, epoch: 2, seq: 3 });
    expect(store.getState().resyncReason).toBe('snapshot_epoch_mismatch');
    expect(store.getState().schema).toBeNull();
    snapshot(2, 4, [1]).slice(1).forEach(store.apply);
    expect(isSnapshotReady(store.getState())).toBe(true);
  });

  it('never falls back to the old descriptor after an empty schema announcement', () => {
    const store = storeFor();
    snapshot(1, 1, [1]).forEach(store.apply);
    store.apply({ type: 'targetSchema', targetId: T, schema: null });
    store.apply(snapshot(2, 4, [1])[1]!);
    expect(store.getState()).toMatchObject({ schema: null, ready: false, resyncReason: 'missing_schema' });
  });

  it('ends tracking once but keeps the last world and its schema for offline resync', () => {
    const store = storeFor();
    store.apply({ type: 'targetSchema', targetId: T, schema, registrationId: 1n, project: 'Mines' });
    snapshot(1, 1, [1]).slice(1).forEach(store.apply);
    const status = (agentConnected: boolean) => store.apply({ type: 'worldStatus', targetId: T, epoch: 1,
      entityCount: 1, ready: true, agentConnected, observeState: agentConnected ? ObserveState.Ready : ObserveState.Idle, tick: 10 });
    status(true);
    const before = store.getState();
    status(false);
    status(false);
    expect(store.getState()).toMatchObject({ session: before.session + 1, agentConnected: false, project: 'Mines', ready: true });
    expect(store.getState().entities).toBe(before.entities);
    expect(store.getState().schema).toBe(before.schema);

    store.clear('manual_resync');
    snapshot(1, 4, [1]).slice(1).forEach(store.apply);
    status(false);
    expect(isSnapshotReady(store.getState())).toBe(true);
    expect(store.getState().entities.get(1n)?.typeName).toBe('Actor');
    expect(store.getState().session).toBe(before.session + 1);

    store.apply({ type: 'targetSchema', targetId: T, schema, registrationId: 2n });
    expect(store.getState().session).toBe(before.session + 2);
    expect(store.getState().entities.size).toBe(0);
    expect(store.getState().schema).toBeNull();
  });

  it('distinguishes adjacent signed 64-bit IDs throughout the wire and store lifecycle', () => {
    const store = storeFor();
    snapshot(1, 1, []).forEach(store.apply);
    const a = 9007199254740992n;
    const b = a + 1n;
    const batch = (seq: number) => new Writer().tag(1, 2).string(T).tag(2, 0).varint(1).tag(3, 0).varint(seq);
    const apply = (body: Writer) => {
      const frame = new Writer().tag(1, 0).varint(1).tag(15, 2).bytes(body.finish()).finish();
      store.apply(decodeMessage(frame)!);
    };
    const spawn = batch(4);
    for (const id of [a, b, -b]) {
      spawn.tag(5, 2).bytes(new Writer().tag(1, 0).varint(id).tag(2, 0).varint(1).finish());
    }
    apply(spawn);
    expect([...store.getState().entities.keys()]).toEqual([a, b, -b]);
    apply(batch(5)
      .tag(8, 2).bytes(new Writer().tag(1, 0).varint(b).tag(2, 0).varint(7).finish())
      .tag(7, 2).bytes(new Writer().tag(1, 0).varint(a).finish()));
    expect(store.getState().entities.get(b)?.space).toBe(7);
    expect(store.getState().entities.has(a)).toBe(false);
    expect(store.getState().entities.get(-b)?.space).toBe(0);
  });

  it('retains the session for a resync but resets it on replacement, disconnect and target change', () => {
    const store = storeFor();
    snapshot(1, 1, [1]).forEach(store.apply);
    const first = store.getState().session;
    store.clear('manual_resync');
    snapshot(2, 1, [1]).forEach(store.apply);
    expect(store.getState().session).toBe(first);
    store.apply({ type: 'resyncRequired', targetId: T, epoch: 2, reason: 'agent_replaced' });
    const second = store.getState().session;
    expect(second).not.toBe(first);
    store.clear('disconnected');
    const third = store.getState().session;
    expect(third).not.toBe(second);
    store.setTarget('cave-2');
    expect(store.getState().session).not.toBe(third);
  });

  it('commits snapshots atomically', () => {
    const store = storeFor();
    const [schemaMsg, begin, chunk, end] = snapshot(1, 1, [1, 2]);
    store.apply(schemaMsg!);
    store.apply(begin!);
    store.apply(chunk!);
    expect(store.getState().entities.size).toBe(0);
    expect(store.getState().snapshotProgress).toEqual({ expectedCount: 2, receivedCount: 2 });
    store.apply(end!);
    const s = store.getState();
    expect(s.ready).toBe(true);
    expect(s.entities.get(2n)?.position).toEqual({ x: 2, y: 0, z: 0 });
    expect(s.entities.get(1n)?.typeName).toBe('Actor');
  });

  it('ignores frames for other targets', () => {
    const store = storeFor();
    snapshot(1, 1, [1]).forEach((m) => store.apply({ ...m, targetId: 'other' } as Message));
    expect(store.getState().ready).toBe(false);
    expect(store.getState().schema).toBeNull();
  });

  it('applies batches and replaces records immutably', () => {
    const store = storeFor();
    snapshot(1, 1, [1, 2]).forEach(store.apply);
    const before = store.getState().entities.get(1n);
    store.apply({
      type: 'batch',
      targetId: T,
      epoch: 1,
      seq: 4,
      tick: 11,
      spawns: [{ id: 3n, typeTag: 1, state: state(3, 9, 1) }],
      deltas: [{ id: 1n, typeTag: 1, revision: 1, mask: 1n, delta: xDelta(1, 7.5) }],
      removals: [{ id: 2n, revision: 2 }],
      moves: [],
    });
    const s = store.getState();
    expect([...s.entities.keys()].sort()).toEqual([1n, 3n]);
    expect(s.entities.get(1n)?.position.x).toBe(7.5);
    expect(s.entities.get(1n)).not.toBe(before);
    expect(before?.position.x).toBe(1);
    expect(s.tick).toBe(11);
  });

  it('records spaces from snapshots, spawns and moves', () => {
    const store = storeFor();
    const [schemaMsg, begin, , end] = snapshot(1, 1, [1, 2]);
    store.apply(schemaMsg!);
    store.apply(begin!);
    store.apply({
      type: 'snapshotChunk',
      targetId: T,
      epoch: 1,
      seq: 2,
      entities: [
        { id: 1n, typeTag: 1, state: state(1, 1, 5), space: 0 },
        { id: 2n, typeTag: 1, state: state(2, 2, 5), space: 3 },
      ],
    });
    store.apply(end!);
    expect(store.getState().entities.get(1n)?.space).toBe(0);
    expect(store.getState().entities.get(2n)?.space).toBe(3);

    const before = store.getState().entities.get(1n);
    store.apply({
      type: 'batch',
      targetId: T,
      epoch: 1,
      seq: 4,
      tick: 11,
      spawns: [{ id: 3n, typeTag: 1, state: state(3, 9, 1), space: 4 }],
      deltas: [{ id: 1n, typeTag: 1, revision: 1, mask: 1n, delta: xDelta(1, 7.5) }],
      removals: [],
      moves: [
        { id: 1n, space: 5 },
        { id: 2n, space: 0 },
        { id: 99n, space: 7 },
      ],
    });
    const s = store.getState();
    expect(s.entities.get(1n)).toMatchObject({ space: 5, position: { x: 7.5 } });
    expect(s.entities.get(2n)?.space).toBe(0);
    expect(s.entities.get(3n)?.space).toBe(4);
    expect(s.entities.has(99n)).toBe(false);
    expect(s.needsResync).toBe(false);
    expect(before?.space).toBe(0);
  });

  it('resyncs on a sequence gap, a batch during a snapshot, or an unknown delta', () => {
    let store = storeFor();
    snapshot(1, 1, [1]).forEach(store.apply);
    store.apply({ type: 'batch', targetId: T, epoch: 1, seq: 9, tick: 0, spawns: [], deltas: [], removals: [], moves: [] });
    expect(store.getState().needsResync).toBe(true);
    expect(store.getState().resyncReason).toMatch(/seq_gap expected=4 got=9/);
    expect(store.getState().entities.size).toBe(0);

    store = storeFor();
    const [s0, begin] = snapshot(1, 1, [1]);
    store.apply(s0!);
    store.apply(begin!);
    store.apply({ type: 'batch', targetId: T, epoch: 1, seq: 2, tick: 0, spawns: [], deltas: [], removals: [], moves: [] });
    expect(store.getState().resyncReason).toBe('batch_during_snapshot');

    store = storeFor();
    snapshot(1, 1, [1]).forEach(store.apply);
    store.apply({ type: 'batch', targetId: T, epoch: 1, seq: 4, tick: 0, spawns: [], deltas: [{ id: 77n, typeTag: 1, revision: 0, mask: 1n, delta: xDelta(77, 1) }], removals: [], moves: [] });
    expect(store.getState().resyncReason).toMatch(/unknown_entity 77/);
  });

  it('treats a new snapshot as a fresh baseline even when seq rewinds', () => {
    const store = storeFor();
    snapshot(1, 10, [1]).forEach(store.apply);
    snapshot(2, 3, [5]).forEach(store.apply);
    const s = store.getState();
    expect(s.needsResync).toBe(false);
    expect([...s.entities.keys()]).toEqual([5n]);
    expect(s.epoch).toBe(2);
  });

  it('clears on resyncRequired and a hub snapshot clears the flag', () => {
    const store = storeFor();
    snapshot(1, 1, [1]).forEach(store.apply);
    store.apply({ type: 'resyncRequired', targetId: T, epoch: 1, reason: 'agent_replaced' });
    expect(store.getState().needsResync).toBe(true);
    expect(store.getState().entities.size).toBe(0);
    snapshot(2, 4, [1]).forEach(store.apply);
    expect(store.getState().needsResync).toBe(false);
  });

  it('does not latch a resync across a disconnect', () => {
    const store = storeFor();
    snapshot(1, 1, [1]).forEach(store.apply);
    store.clear('disconnected');
    expect(store.getState().needsResync).toBe(false);
    expect(store.getState().ready).toBe(false);
  });

  it('tracks world status and clears stale target errors', () => {
    const store = storeFor();
    store.apply({ type: 'error', code: 'target_not_found', message: '', targetId: T });
    expect(store.getState().lastError?.code).toBe('target_not_found');
    store.apply({ type: 'worldStatus', targetId: T, epoch: 3, entityCount: 4, ready: false, agentConnected: true, observeState: ObserveState.Starting, tick: 99 });
    const s = store.getState();
    expect(s.lastError).toBeNull();
    expect(s.agentConnected).toBe(true);
    expect(s.observeState).toBe(ObserveState.Starting);
    expect(s.statusEntityCount).toBe(4);
  });

  it('resets everything when the target changes', () => {
    const store = storeFor();
    snapshot(1, 1, [1]).forEach(store.apply);
    store.setTarget('cave-2');
    const s = store.getState();
    expect(s.targetId).toBe('cave-2');
    expect(s.entities.size).toBe(0);
    expect(s.schema).toBeNull();
    expect(s.hasSeq).toBe(false);
  });
});
