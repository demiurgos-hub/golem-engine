import { describe, expect, it } from 'vitest';
import { EntityFields } from '../protocol/fields';
import { createEntityStore, type EntityRecord } from '../store/entityStore';
import { EMPTY_FILTERS, filterEntities, hasActiveFilters, reconcile, spacesOf, startObservation, typeNameMatcher } from './filters';
import { DEFAULT_CAMERA, densityGrid, pickEntity } from '../features/map/projection';

function record(id: bigint, typeName: string, space: number): EntityRecord {
  return { id, typeTag: 1, typeName, space, position: { x: 0, y: 0, z: 0 }, fields: EntityFields.parse(1, new Uint8Array()) };
}

const rows = [record(3n, 'Crate', 2), record(1n, 'Actor', 0), record(2n, 'Actor', 2), record(4n, 'Actor', 5)];
const snap = { ...createEntityStore().getState(), ready: true, entities: new Map(rows.map((e) => [e.id, e])),
  schema: { fingerprint: 'f', dimensions: 2, removedTag: 3, types: [], entities: [] } };
const spaces = spacesOf(rows);
const watching = { ...startObservation(0), space: 0, selectedId: 2n, following: true, stars: new Set([2n]) };

describe('one space', () => {
  it('matches type names consistently and detects each active filter', () => {
    expect(['Actor', 'Crate', 'Reactor'].filter(typeNameMatcher(' aCt '))).toEqual(['Actor', 'Reactor']);
    expect(hasActiveFilters(EMPTY_FILTERS)).toBe(false);
    for (const patch of [{ query: '#1' }, { typeNames: ['Actor'] }, { starredOnly: true }]) {
      expect(hasActiveFilters({ ...EMPTY_FILTERS, ...patch })).toBe(true);
    }
  });

  it('uses the lowest available space and keeps it until it disappears', () => {
    expect(spaces).toEqual([0, 2, 5]);
    const initial = reconcile(startObservation(0), snap, spaces, EMPTY_FILTERS);
    expect(initial.space).toBe(0);
    expect(reconcile({ ...initial, space: 2 }, snap, spaces, EMPTY_FILTERS).space).toBe(2);
    expect(reconcile(initial, snap, [2, 5], EMPTY_FILTERS).space).toBe(2);
    expect(reconcile(initial, { ...snap, entities: new Map() }, [], EMPTY_FILTERS).space).toBeNull();
    expect(filterEntities(rows, null, EMPTY_FILTERS, new Set()).filteredEntities).toEqual([]);
  });

  it('combines type, query and stars without mixing spaces or hiding other type counts', () => {
    const stars = new Set([1n, 2n, 3n]);
    const view = filterEntities(rows, 2, { ...EMPTY_FILTERS, query: 'A', typeNames: ['Actor'], starredOnly: true }, stars);
    expect(view.filteredEntities.map((e) => e.id)).toEqual([2n]);
    expect(view.spaceCount).toBe(2);
    expect([...view.counts]).toEqual([['Crate', 1], ['Actor', 1]]);
    expect(filterEntities(rows, 5, { ...EMPTY_FILTERS, starredOnly: true }, stars).filteredEntities).toEqual([]);
    expect(reconcile(watching, snap, spaces, { ...EMPTY_FILTERS, query: 'missing' })).toMatchObject({
      space: 0, selectedId: null, following: false, stars: watching.stars,
    });
  });

  it('matches exact and partial IDs and sorts them numerically beyond Number precision', () => {
    const ids = [9007199254740993n, 12n, 2n, 9007199254740992n];
    const records = ids.map((id) => record(id, 'Actor', 0));
    const find = (query: string) => filterEntities(records, 0, { ...EMPTY_FILTERS, query }, new Set()).filteredEntities.map((e) => e.id);
    expect(find('act')).toEqual([2n, 12n, 9007199254740992n, 9007199254740993n]);
    expect(find('12')).toEqual([12n]);
    expect(find('#2')).toEqual([2n]);
    expect(find(' #9007199254740993 ')).toEqual([9007199254740993n]);
  });

  it('previews signed ID prefixes without rounding or committing a colliding exact ID', () => {
    const ids = [-9007199254740993n, -9007199254740992n, -9n, 1n, 1042n];
    const records = ids.map((id) => record(id, 'Actor', 0));
    const find = (query: string, idPrefix: boolean) =>
      filterEntities(records, 0, { ...EMPTY_FILTERS, query, idPrefix }, new Set()).filteredEntities.map((e) => e.id);
    expect(find('#', false)).toEqual(ids);
    expect(find('#1', true)).toEqual([1n, 1042n]);
    expect(find('#1', false)).toEqual([1n]);
    expect(find('#-', true)).toEqual(ids.slice(0, 3));
    expect(find('#-9', true)).toEqual(ids.slice(0, 3));
    expect(find('#-9007199254740993', false)).toEqual([ids[0]]);
  });

  it('follows across spaces before fallback and never broadens the filters', () => {
    expect(reconcile(watching, snap, [2, 5], EMPTY_FILTERS)).toMatchObject({ space: 2, following: true, selectedId: 2n });
    expect(reconcile({ ...watching, following: false }, snap, spaces, EMPTY_FILTERS)).toMatchObject({ space: 0, selectedId: null });
    expect(reconcile(watching, snap, spaces, { ...EMPTY_FILTERS, typeNames: ['Crate'] })).toMatchObject({ space: 0, following: false });
    expect(reconcile({ ...watching, stars: new Set() }, snap, spaces, { ...EMPTY_FILTERS, starredOnly: true }).following).toBe(false);
  });

  it('preserves stars through an incomplete resync and drops removed entities and previous sessions', () => {
    const empty = { ...snap, entities: new Map() };
    expect(reconcile(watching, { ...empty, needsResync: true }, [], EMPTY_FILTERS)).toBe(watching);
    expect(reconcile(watching, { ...empty, snapshotProgress: { expectedCount: 4, receivedCount: 2 } }, [], EMPTY_FILTERS)).toBe(watching);
    expect(reconcile(watching, snap, spaces, EMPTY_FILTERS).stars.has(2n)).toBe(true);
    expect(reconcile(watching, empty, [], EMPTY_FILTERS).stars.size).toBe(0);
    expect(reconcile(watching, { ...snap, session: 1 }, spaces, EMPTY_FILTERS)).toMatchObject({ stars: new Set(), selectedId: null, following: false });
  });

  it('bins only matching positions, switches projection and ignores out-of-view points', () => {
    const entities = filterEntities(rows, 2, EMPTY_FILTERS, new Set()).filteredEntities;
    const points = entities.map((e, i) => ({ ...e, position: { x: 0, y: 0, z: i * 5 } }));
    expect(densityGrid(points, 'xy', DEFAULT_CAMERA, 144, 144).peak).toBe(2);
    expect(densityGrid(points, 'xz', DEFAULT_CAMERA, 144, 144).peak).toBe(1);
    expect(densityGrid(points, 'xz', { ...DEFAULT_CAMERA, ca: 200 }, 144, 144).peak).toBe(0);
    expect(pickEntity(points, 'xz', 0, 5, DEFAULT_CAMERA)?.id).toBe(3n);
  });
});
