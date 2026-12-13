import type { EntityRecord, EntityStoreSnapshot } from '../store/entityStore';

export interface ClientFilters {
  query: string;
  typeNames: string[];
  starredOnly: boolean;
}

export const EMPTY_FILTERS: ClientFilters = { query: '', typeNames: [], starredOnly: false };

export interface Observation {
  session: number;
  space: number | null;
  selectedId: bigint | null;
  following: boolean;
  stars: ReadonlySet<bigint>;
}

export function startObservation(session: number): Observation {
  return { session, space: null, selectedId: null, following: false, stars: new Set() };
}

export function spacesOf(entities: Iterable<EntityRecord>): number[] {
  const spaces = new Set<number>();
  for (const entity of entities) spaces.add(entity.space);
  return [...spaces].sort((a, b) => a - b);
}

function predicate(filters: ClientFilters, stars: ReadonlySet<bigint>) {
  const q = filters.query.trim().toLowerCase();
  return (e: EntityRecord) => {
    if (filters.starredOnly && !stars.has(e.id)) return false;
    if (q.startsWith('#')) return String(e.id) === q.slice(1);
    return !q || e.typeName.toLowerCase().includes(q) || String(e.id).includes(q);
  };
}

/** Resolve the tracked ID in the whole snapshot before restricting the view to one space. */
export function reconcile(
  previous: Observation, snap: EntityStoreSnapshot, spaces: readonly number[], filters: ClientFilters,
): Observation {
  const current = previous.session === snap.session ? previous : startObservation(snap.session);
  if (!snap.ready || snap.snapshotProgress || snap.needsResync) return current;

  let { space, stars, selectedId, following } = current;
  if (stars.size && [...stars].some((id) => !snap.entities.has(id))) {
    stars = new Set([...stars].filter((id) => snap.entities.has(id)));
  }
  const entity = selectedId === null ? null : snap.entities.get(selectedId);
  if (!entity || !predicate(filters, stars)(entity) ||
      (filters.typeNames.length && !filters.typeNames.includes(entity.typeName)) ||
      (!following && entity.space !== space)) {
    selectedId = null;
    following = false;
  } else if (following) {
    space = entity.space;
  }
  if (space === null || !spaces.includes(space)) space = spaces[0] ?? null;
  if (space === current.space && selectedId === current.selectedId && following === current.following && stars === current.stars) return current;
  return { session: current.session, space, selectedId, following, stars };
}

export function filterEntities(
  entities: Iterable<EntityRecord>, space: number | null, filters: ClientFilters, stars: ReadonlySet<bigint>,
) {
  const filteredEntities: EntityRecord[] = [];
  const counts = new Map<string, number>();
  const matches = predicate(filters, stars);
  const types = new Set(filters.typeNames);
  let spaceCount = 0;
  for (const e of entities) {
    if (e.space !== space) continue;
    spaceCount++;
    if (!matches(e)) continue;
    counts.set(e.typeName, (counts.get(e.typeName) ?? 0) + 1);
    if (!types.size || types.has(e.typeName)) filteredEntities.push(e);
  }
  filteredEntities.sort((a, b) => a.typeName.localeCompare(b.typeName) || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));
  return { filteredEntities, counts, spaceCount };
}
