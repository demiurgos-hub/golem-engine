import type { Schema } from '../protocol/messages';
import type { InspectorTarget } from '../api/targets';
import type { EntityRecord } from '../store/entityStore';
import './markerDefinitions.js';

export const { markerShapes, swatches, darkMarker, darkOutline } = globalThis.golemInspectorMarkers;
const { palette } = globalThis.golemInspectorMarkers;

export type EntityShape = keyof typeof markerShapes;
export interface MarkerStyle { color: string; shape: EntityShape }
export type Profile = ReadonlyMap<string, MarkerStyle>;

export function entityLabel(entity: Pick<EntityRecord, 'typeName' | 'id'>): string {
  return `${entity.typeName} #${entity.id}`;
}

/** FNV-1a: a stable hash so a type keeps its color across sessions and games. */
export function hashString(s: string): number {
  let h = 0x811c9dc5;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return h >>> 0;
}

const defaults: EntityShape[] = ['circle', 'square', 'diamond', 'triangle', 'cross', 'hex', 'ring', 'star'];

export function defaultMarker(name: string, index: number): MarkerStyle {
  const hash = hashString(name);
  return { color: palette[(hash >>> 4) % palette.length]!, shape: defaults[(index < 0 ? hash : index) % defaults.length]! };
}

export function profileKey(target: Pick<InspectorTarget, 'targetId' | 'labels'>): string {
  const project = target.labels.project?.trim();
  return 'golem-inspector.appearance.v1.' + (project ? 'project.' + project : 'target.' + target.targetId);
}

export const validColor = /^#[0-9a-f]{6}$/i;

export function loadProfile(key: string): Profile {
  const result = new Map<string, MarkerStyle>();
  try {
    const saved = JSON.parse(localStorage.getItem(key) ?? '{}') as Record<string, MarkerStyle>;
    for (const [name, style] of Object.entries(saved)) {
      if (typeof style?.color === 'string' && validColor.test(style.color) &&
          typeof style.shape === 'string' && Object.hasOwn(markerShapes, style.shape)) {
        result.set(name, { color: style.color, shape: style.shape });
      }
    }
  } catch {
    // Invalid or unavailable storage leaves the schema defaults intact.
  }
  return result;
}

/** Map plane: which entity axes become screen X and screen Y. */
export type Plane = 'xz' | 'xy';

/** 3D games are viewed top-down on X/Z; 2D games on X/Y. */
export function defaultPlane(schema: Schema | null): Plane {
  return schema?.dimensions === 3 ? 'xz' : 'xy';
}
