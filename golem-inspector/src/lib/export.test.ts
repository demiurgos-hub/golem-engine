import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';
import { Writer } from '../protocol/codec';
import { decodeMessage, type Schema } from '../protocol/messages';
import { createEntityStore, makeRecord } from '../store/entityStore';
import { exportBlob, fullState } from './export';

const id = 9007199254740993n;
const schema: Schema = {
  dimensions: 2, fingerprint: '', types: [], removedTag: 5,
  entities: [{
    name: 'Actor', stateTag: 1, deltaTag: 2, global: false, is3d: false,
    fields: ['bytes', 'int64', 'uint64', 'sint64'].map((type, i) => ({
      name: type, type, tag: i + 1, kind: 0, bit: i, role: 'variable', keyType: '', ownerOnly: false, sync: '',
    })),
  }],
};
const state = new Writer().tag(1, 2).bytes(new Uint8Array([0, 255, 128])).tag(2, 0).varint(-id)
  .tag(3, 0).varint(1).tag(1000, 0).varint(id).finish();
const actor = makeRecord(schema, { typeTag: 1, id, state, space: 3 });

describe('copy and export', () => {
  it('exports bytes, exact integers, revision and absent defaults without rounding', () => {
    expect(fullState(actor, schema)).toMatchObject({
      id: String(id), revision: String(id), space: 3, type: 'Actor',
      variables: { bytes: 'AP+A', int64: String(-id), uint64: '1', sint64: '0' }, defaulted: ['sint64'],
    });
  });

  it('preserves nested objects and repeated values in a real baked state', () => {
    const reg = decodeMessage(readFileSync(new URL('../protocol/testdata/baked_register.bin', import.meta.url)));
    if (reg?.type !== 'register' || !reg.schema) throw new Error('registration fixture');
    const typeTag = reg.schema.entities.find((e) => e.name === 'Actor')!.stateTag;
    const state = readFileSync(new URL('../protocol/testdata/baked_actor_state.bin', import.meta.url));
    const data = fullState(makeRecord(reg.schema, { id, typeTag, state }), reg.schema);
    expect(data.variables.recipes).toMatchObject([
      { inputs: [{ count: 0 }, { count: 2 }] }, { inputs: [{ count: 0 }] },
    ]);
  });

  it('retains the original snapshot across batches and includes all matching records', async () => {
    const store = createEntityStore();
    const targetId = 'cave';
    store.setTarget(targetId);
    store.apply({ type: 'targetSchema', targetId, schema });
    store.apply({ type: 'snapshotBegin', targetId, seq: 1, epoch: 1, tick: 1, entityCount: 1500 });
    store.apply({ type: 'snapshotChunk', targetId, seq: 2, epoch: 1,
      entities: Array.from({ length: 1500 }, (_, i) => ({ typeTag: 1, state, id: BigInt(i), space: 3 })) });
    store.apply({ type: 'snapshotEnd', targetId, seq: 3, epoch: 1 });
    const captured = store.getState();
    const pending = exportBlob([...captured.entities.values()], captured.schema!, 'full');
    store.apply({ type: 'batch', targetId, seq: 4, epoch: 1, tick: 2,
      spawns: [{ id: 1500n, typeTag: 1, state }], removals: [{ id: 1498n, revision: 1 }],
      moves: [{ id: 1499n, space: 4 }],
      deltas: [{ id: 1499n, typeTag: 2, revision: 1, mask: 2n, delta: new Writer().tag(2, 0).varint(17).finish() }] });
    expect(store.getState().entities.has(1498n)).toBe(false);
    expect(fullState(store.getState().entities.get(1499n)!, schema)).toMatchObject({ space: 4, variables: { int64: '17' } });
    store.apply({ type: 'targetSchema', targetId, schema: { ...schema, entities: [] } });
    const output = JSON.parse(await (await pending).text());
    expect(output).toHaveLength(1500);
    expect(output[1498].id).toBe('1498');
    expect(output[1499]).toMatchObject({ space: 3, id: '1499', variables: { int64: String(-id) } });
  });

  it('quotes CSV columns and omits variables from both summary formats', async () => {
    const csv = await (await exportBlob([{ ...actor, typeName: 'Actor, "1"' }], schema, 'csv')).text();
    expect(csv).toBe('id,type,space,x,y,z,revision\r\n' + id + ',"Actor, ""1""",3,0,0,0,' + id + '\r\n');
    const output = JSON.parse(await (await exportBlob([actor], schema, 'summary')).text());
    expect(output[0]).not.toHaveProperty('variables');
    expect(output[0].id).toBe(String(id));
  });

  it('reports an unreadable variable instead of silently exporting incomplete state', async () => {
    const bad = makeRecord(schema, { typeTag: 1, id, state: new Writer().tag(1, 0).varint(8).finish() });
    await expect(exportBlob([bad], schema, 'full')).rejects.toThrow('Could not decode Actor');
  });
});
