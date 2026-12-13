import type { Schema } from '../protocol/messages';
import type { InspectorTarget } from '../api/targets';

export const markerShapes = {
  circle: 'M-10 0a10 10 0 1 0 20 0a10 10 0 1 0-20 0Z',
  square: 'M-7-9H7Q9-9 9-7V7Q9 9 7 9H-7Q-9 9-9 7V-7Q-9-9-7-9Z',
  diamond: 'M0-12 12 0 0 12-12 0Z',
  triangle: 'M0-12 12 9H-12Z',
  hex: 'M-11 0-5.5-9.5H5.5L11 0 5.5 9.5H-5.5Z',
  star: 'M0-12 3.6-4 12-3 5.8 2.8 7.3 11 0 7-7.3 11-5.8 2.8-12-3-3.6-4Z',
  cross: 'M-3-10H3V-3H10V3H3V10H-3V3H-10V-3H-3Z',
  ring: 'M-10 0a10 10 0 1 0 20 0a10 10 0 1 0-20 0ZM-5 0a5 5 0 1 0 10 0a5 5 0 1 0-10 0Z',
  tree: 'M0-12 8 0H5L11 8H2V12H-2V8H-11L-5 0H-8Z',
  shield: 'M0-11 10-7V-1Q10 7 0 12Q-10 7-10-1V-7Z',
  heart: 'M0 11-9 2C-16-6-6-14 0-7C6-14 16-6 9 2Z',
  bolt: 'M1-12H10L3-2H9L-6 12-3 2H-9Z',
  flag: 'M-9-11H10L6-4 10 3H-5V11H-9Z',
  pin: 'M0 12Q-9 2-9-3A9 9 0 0 1 9-3Q9 2 0 12ZM-3.5-3a3.5 3.5 0 1 0 7 0a3.5 3.5 0 1 0-7 0Z',
  arrow: 'M0-12 11 10 0 5-11 10Z',
  burst: 'M0-12 3-5 10-9 5-2 12 0 5 3 10 9 3 5 0 12-3 5-10 9-5 3-12 0-5-2-10-9-3-5Z'
};

const palette = ['#ff839c', '#ff9767', '#ffbf69', '#ded778', '#80c487', '#57d6c1', '#7dd3e4', '#79b6ff', '#b29bff', '#e599ea'];
export const swatches = [...palette, '#e5eaf2', '#94a4ba'];

export type EntityShape = keyof typeof markerShapes;
export interface MarkerStyle { color: string; shape: EntityShape }
export type Profile = ReadonlyMap<string, MarkerStyle>;

export function darkMarker(color: string) {
  const rgb = parseInt(color.slice(1), 16);
  return 0.21 * (rgb >> 16) + 0.72 * ((rgb >> 8) & 255) + 0.07 * (rgb & 255) < 82;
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
