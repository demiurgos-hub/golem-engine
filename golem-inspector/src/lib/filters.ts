import { isSnapshotReady, type EntityRecord, type EntityStoreSnapshot } from '../store/entityStore';

export interface ClientFilters {
  query: string;
  idPrefix: boolean;
  typeNames: string[];
  starredOnly: boolean;
}

export const EMPTY_FILTERS: ClientFilters = { query: '', idPrefix: false, typeNames: [], starredOnly: false };

export function hasActiveFilters(filters: ClientFilters): boolean {
  return !!filters.query || filters.typeNames.length > 0 || filters.starredOnly;
}

export function typeNameMatcher(query: string) {
  const search = query.trim().toLowerCase();
  return (name: string) => name.toLowerCase().includes(search);
}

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

/** Count matches from unselected types in the type picker without including them in the view. */
function classifyEntity(filters: ClientFilters, stars: ReadonlySet<bigint>) {
  const q = filters.query.trim().toLowerCase();
  const matchesName = typeNameMatcher(q);
  const id = q.startsWith('#') ? q.slice(1) : null;
  const types = new Set(filters.typeNames);
  return (e: EntityRecord): 'excluded' | 'other-type' | 'match' => {
    if (filters.starredOnly && !stars.has(e.id)) return 'excluded';
    if (id !== null) {
      if (id && !(filters.idPrefix ? String(e.id).startsWith(id) : String(e.id) === id)) return 'excluded';
    } else if (q && !matchesName(e.typeName) && !String(e.id).includes(q)) return 'excluded';
    return types.size && !types.has(e.typeName) ? 'other-type' : 'match';
  };
}

/** Resolve the tracked ID in the whole snapshot before restricting the view to one space. */
export function reconcile(
  previous: Observation, snap: EntityStoreSnapshot, spaces: readonly number[], filters: ClientFilters,
): Observation {
  const current = previous.session === snap.session ? previous : startObservation(snap.session);
  if (!isSnapshotReady(snap)) return current;

  let { space, stars, selectedId, following } = current;
  if (stars.size && [...stars].some((id) => !snap.entities.has(id))) {
    stars = new Set([...stars].filter((id) => snap.entities.has(id)));
  }
  const entity = selectedId === null ? null : snap.entities.get(selectedId);
  if (!entity || classifyEntity(filters, stars)(entity) !== 'match' ||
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
  const classify = classifyEntity(filters, stars);
  let spaceCount = 0;
  for (const e of entities) {
    if (e.space !== space) continue;
    spaceCount++;
    const result = classify(e);
    if (result === 'excluded') continue;
    counts.set(e.typeName, (counts.get(e.typeName) ?? 0) + 1);
    if (result === 'match') filteredEntities.push(e);
  }
  filteredEntities.sort((a, b) => a.typeName.localeCompare(b.typeName) || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));
  return { filteredEntities, counts, spaceCount };
}
