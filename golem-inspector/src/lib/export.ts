import { decodeEntity, readRevision, type DecodedField, type Value } from '../protocol/decode';
import { entityByTag, type Schema } from '../protocol/messages';
import type { EntityRecord } from '../store/entityStore';
import { entityLabel } from './entityTypes';

export type ExportMode = 'csv' | 'summary' | 'full';

function fieldsJSON(fields: DecodedField[]) {
  return Object.fromEntries(fields.map(({ field, value }) => [field.name, valueJSON(value)]));
}

function valueJSON(value: Value): unknown {
  switch (value.kind) {
    case 'error': throw new Error(value.message);
    case 'message': return fieldsJSON(value.fields);
    case 'list': return value.items.map(valueJSON);
    case 'map':
      return value.entries.map(({ key, value }) => ({ key: valueJSON(key), value: valueJSON(value) }));
    case 'scalar': {
      const scalar = value.value;
      if (scalar instanceof Uint8Array) {
        let bytes = '';
        for (let i = 0; i < scalar.length; i += 8192) bytes += String.fromCharCode(...scalar.subarray(i, i + 8192));
        return btoa(bytes);
      }
      if (typeof scalar === 'bigint' || ['uint64', 'int64', 'sint64'].includes(value.type)) return String(scalar);
      if (typeof scalar === 'number' && !Number.isFinite(scalar)) return String(scalar);
      return scalar;
    }
  }
}

function summary(e: EntityRecord) {
  return { id: String(e.id), type: e.typeName, space: e.space, position: e.position, revision: String(readRevision(e.fields)) };
}

export function fullState(e: EntityRecord, schema: Schema) {
  const descriptor = entityByTag(schema, e.typeTag);
  if (!descriptor) throw new Error('Missing schema for ' + e.typeName);
  const decoded = decodeEntity(schema, descriptor, e.fields);
  const variables = decoded.fields.filter((f) => f.field.role === 'variable');
  try {
    return {
      ...summary(e), typeTag: e.typeTag, variables: fieldsJSON(variables),
      defaulted: variables.filter((f) => !f.present).map((f) => f.field.name),
      unknown: decoded.unknown,
    };
  } catch (error) {
    throw new Error('Could not decode ' + entityLabel(e), { cause: error });
  }
}

function csvRow(e: EntityRecord) {
  const { id, type, space, position, revision } = summary(e);
  const safeType = (/^\s*[=+@-]/.test(type) ? "'" : '') + type.replaceAll('"', '""');
  return [id, '"' + safeType + '"', space, position.x, position.y, position.z, revision].join(',');
}

// Store records are immutable. Retain the requested rows and schema while new batches arrive.
export async function exportBlob(rows: readonly EntityRecord[], schema: Schema, mode: ExportMode): Promise<Blob> {
  const csv = mode === 'csv';
  const parts = [csv ? 'id,type,space,x,y,z,revision' : '['];
  for (let i = 0; i < rows.length; i++) {
    const row = rows[i]!;
    if (i > 0 && i % 200 === 0) await new Promise((resolve) => setTimeout(resolve, 0));
    if (csv) parts.push('\r\n', csvRow(row));
    else parts.push(i ? ',\n' : '\n', JSON.stringify(mode === 'full' ? fullState(row, schema) : summary(row)));
  }
  parts.push(csv ? '\r\n' : '\n]\n');
  return new Blob(parts, { type: csv ? 'text/csv;charset=utf-8' : 'application/json' });
}
