import type { Plane } from '../../lib/entityTypes';
import type { EntityRecord } from '../../store/entityStore';

/** Camera over the map plane: a is world X, b is world Z or Y (screen down). */
export interface Camera {
  ca: number;
  cb: number;
  /** Pixels per world unit */
  scale: number;
}

export const MIN_SCALE = 0.05;
export const MAX_SCALE = 200;
export const DEFAULT_CAMERA: Camera = { ca: 0, cb: 0, scale: 8 };
const PICK_RADIUS_PX = 14;

export function axisB(e: EntityRecord, plane: Plane): number {
  return plane === 'xz' ? e.position.z : e.position.y;
}

export function hasPosition(e: EntityRecord, plane: Plane): boolean {
  return Number.isFinite(e.position.x) && Number.isFinite(axisB(e, plane));
}

export function worldToScreen(a: number, b: number, cam: Camera, w: number, h: number) {
  return { sx: w / 2 + (a - cam.ca) * cam.scale, sy: h / 2 + (b - cam.cb) * cam.scale };
}

export function screenToWorld(sx: number, sy: number, cam: Camera, w: number, h: number) {
  return { a: cam.ca + (sx - w / 2) / cam.scale, b: cam.cb + (sy - h / 2) / cam.scale };
}

export function fitCamera(entities: EntityRecord[], plane: Plane, width: number, height: number): Camera {
  let minA = Infinity;
  let maxA = -Infinity;
  let minB = Infinity;
  let maxB = -Infinity;
  for (const e of entities) {
    if (!hasPosition(e, plane)) continue;
    const b = axisB(e, plane);
    minA = Math.min(minA, e.position.x);
    maxA = Math.max(maxA, e.position.x);
    minB = Math.min(minB, b);
    maxB = Math.max(maxB, b);
  }
  if (!Number.isFinite(minA)) return DEFAULT_CAMERA;
  const pad = 8;
  const spanA = Math.max(maxA - minA, 10) + pad * 2;
  const spanB = Math.max(maxB - minB, 10) + pad * 2;
  const scale = Math.min(MAX_SCALE, Math.max(MIN_SCALE, Math.min((width - 48) / spanA, (height - 72) / spanB) * 0.9));
  return { ca: minA / 2 + maxA / 2, cb: minB / 2 + maxB / 2, scale };
}

export function pickEntity(entities: EntityRecord[], plane: Plane, a: number, b: number, cam: Camera): EntityRecord | null {
  let best: EntityRecord | null = null;
  let bestDist = PICK_RADIUS_PX / cam.scale;
  for (const e of entities) {
    const d = Math.hypot(e.position.x - a, axisB(e, plane) - b);
    if (d < bestDist) {
      bestDist = d;
      best = e;
    }
  }
  return best;
}

export function densityGrid(entities: EntityRecord[], plane: Plane, cam: Camera, w: number, h: number) {
  const size = Math.max(24, Math.ceil(Math.max(w, h) / 100));
  const cols = Math.ceil(w / size);
  const cells = new Uint32Array(cols * Math.ceil(h / size));
  let peak = 0;
  for (const e of entities) {
    const { sx, sy } = worldToScreen(e.position.x, axisB(e, plane), cam, w, h);
    if (!(sx >= 0 && sx < w && sy >= 0 && sy < h)) continue;
    const index = Math.floor(sy / size) * cols + Math.floor(sx / size);
    cells[index] = cells[index]! + 1;
    peak = Math.max(peak, cells[index]!);
  }
  return { cells, cols, size, peak };
}
