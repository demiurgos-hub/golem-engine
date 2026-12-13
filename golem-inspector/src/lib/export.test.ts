import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';
import { Writer } from '../protocol/codec';
import { decodeMessage, type Schema } from '../protocol/messages';
import { makeRecord } from '../store/entityStore';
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
    const input = new Map(Array.from({ length: 1500 }, (_, i) => [i, { ...actor, id: BigInt(i) }]));
    const pending = exportBlob([...input.values()], schema, 'full');
    input.set(1499, { ...actor, space: 4 });
    const output = JSON.parse(await (await pending).text());
    expect(output).toHaveLength(1500);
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
