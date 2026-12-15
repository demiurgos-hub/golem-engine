import { darkMarker, darkOutline, entityLabel, markerShapes, type MarkerStyle, type Plane } from '../../lib/entityTypes';
import type { EntityRecord } from '../../store/entityStore';
import { axisB, densityGrid, hasPosition, worldToScreen, type Camera } from './projection';

const paper = '#0e141b';
const heatColors = ['71,143,242', '55,186,222', '71,216,190', '250,200,94', '250,128,80'];
const paths = new Map(Object.entries(markerShapes).map(([name, path]) => [name, new Path2D(path)]));

function grid(ctx: CanvasRenderingContext2D, cam: Camera, w: number, h: number) {
  const raw = 74 / cam.scale;
  const pow = 10 ** Math.floor(Math.log10(raw));
  const step = (raw / pow < 2 ? 2 : raw / pow < 5 ? 5 : 10) * pow;
  const gap = step * cam.scale;
  const origin = worldToScreen(0, 0, cam, w, h);
  ctx.font = '11px "Cascadia Mono", Consolas, monospace';
  ctx.textAlign = 'center';
  ctx.textBaseline = 'middle';
  ctx.fillStyle = '#c8dbed';
  const minor = gap / 5;
  ctx.globalAlpha = 0.21;
  for (let x = origin.sx % minor; x < w; x += minor) {
    for (let y = origin.sy % minor; y < h; y += minor) ctx.fillRect(Math.round(x), Math.round(y), 1.15, 1.15);
  }
  for (const horizontal of [false, true]) {
    const zero = horizontal ? origin.sy : origin.sx;
    const max = horizontal ? h : w;
    for (let p = zero % gap; p < max; p += gap) {
      const n = Math.round((p - zero) / gap);
      ctx.globalAlpha = n === 0 ? 0.25 : 0.08;
      if (horizontal) ctx.fillRect(0, Math.round(p), w, 1);
      else ctx.fillRect(Math.round(p), 0, 1, h);
      if (p < 34 || p > max - 24) continue;
      ctx.globalAlpha = 0.65;
      ctx.fillText(String(+(n * step).toFixed(2)), horizontal ? 21 : p, horizontal ? p : 15);
    }
  }
  ctx.globalAlpha = 1;
}

function heat(ctx: CanvasRenderingContext2D, data: ReturnType<typeof densityGrid>) {
  const { cells, cols, size, peak } = data;
  cells.forEach((count, i) => {
    if (!count) return;
    const x = (i % cols + 0.5) * size;
    const y = (Math.floor(i / cols) + 0.5) * size;
    const r = size * 1.45;
    const strength = count / Math.max(peak, 3);
    const gradient = ctx.createRadialGradient(x, y, 0, x, y, r);
    const color = heatColors[Math.round(strength * (heatColors.length - 1))];
    gradient.addColorStop(0, 'rgba(' + color + ',' + (0.09 + strength * 0.45) + ')');
    gradient.addColorStop(1, 'rgba(' + color + ',0)');
    ctx.fillStyle = gradient;
    ctx.fillRect(x - r, y - r, 2 * r, 2 * r);
  });
}

function drawScale(ctx: CanvasRenderingContext2D, peak: number, w: number, h: number) {
  const y = h - 52;
  const compact = w < 400;
  const label = 'Peak ' + peak + (compact ? '' : ' / cell');
  const width = compact ? 6 : 11;
  ctx.font = '11px "Cascadia Mono", Consolas, monospace';
  ctx.textAlign = 'left';
  ctx.textBaseline = 'middle';
  ctx.fillStyle = '#161c25ed';
  ctx.beginPath();
  ctx.roundRect(16, y, ctx.measureText(label).width + 29 + width * heatColors.length, 26, 6);
  ctx.fill();
  heatColors.forEach((rgb, i) => {
    ctx.fillStyle = 'rgb(' + rgb + ')';
    ctx.fillRect(26 + i * width, y + 10, width - 1, 6);
  });
  ctx.fillStyle = '#e0e8ef';
  ctx.fillText(label, 33 + width * heatColors.length, y + 13);
}

function drawMarker(ctx: CanvasRenderingContext2D, x: number, y: number, style: MarkerStyle, size: number, active: boolean) {
  ctx.save();
  ctx.translate(x, y);
  ctx.fillStyle = style.color;
  const dark = darkMarker(style.color);
  if (active) {
    ctx.beginPath();
    ctx.arc(0, 0, 20, 0, 2 * Math.PI);
    ctx.globalAlpha = 0.18;
    ctx.fill();
    ctx.globalAlpha = 1;
    ctx.strokeStyle = dark ? darkOutline : style.color;
    ctx.stroke();
    ctx.beginPath();
    ctx.arc(0, 0, 12, 0, 2 * Math.PI);
    ctx.fillStyle = paper;
    ctx.fill();
    ctx.stroke();
    ctx.fillStyle = style.color;
  }
  const path = paths.get(style.shape)!;
  ctx.scale(size / 10, size / 10);
  ctx.lineWidth = 13 / size;
  ctx.strokeStyle = dark ? darkOutline : paper;
  ctx.lineJoin = 'round';
  ctx.stroke(path);
  ctx.fill(path, 'evenodd');
  ctx.restore();
}

export function paint(canvas: HTMLCanvasElement, w: number, h: number, cam: Camera, plane: Plane,
  entities: EntityRecord[], selected: EntityRecord | null, marker: (name: string) => MarkerStyle,
  showGrid: boolean, density: boolean) {
  const ctx = canvas.getContext('2d');
  if (!ctx) return;
  const dpr = window.devicePixelRatio || 1;
  if (canvas.width !== Math.round(w * dpr)) canvas.width = Math.round(w * dpr);
  if (canvas.height !== Math.round(h * dpr)) canvas.height = Math.round(h * dpr);
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.fillStyle = paper;
  ctx.fillRect(0, 0, w, h);
  if (showGrid) grid(ctx, cam, w, h);
  const cells = density ? densityGrid(entities, plane, cam, w, h) : null;
  if (cells) heat(ctx, cells);

  const radius = Math.max(3, Math.min(6, cam.scale * 1.7));
  for (const e of entities) {
    if (e === selected || !hasPosition(e, plane)) continue;
    const { sx, sy } = worldToScreen(e.position.x, axisB(e, plane), cam, w, h);
    if (sx < -20 || sy < -20 || sx > w + 20 || sy > h + 20) continue;
    drawMarker(ctx, sx, sy, marker(e.typeName), radius, false);
  }
  if (selected && hasPosition(selected, plane)) {
    const { sx, sy } = worldToScreen(selected.position.x, axisB(selected, plane), cam, w, h);
    drawMarker(ctx, sx, sy, marker(selected.typeName), 7, true);
    const label = entityLabel(selected);
    ctx.font = '12px "Cascadia Mono", Consolas, monospace';
    ctx.textAlign = 'center';
    ctx.textBaseline = 'middle';
    const width = ctx.measureText(label).width + 16;
    ctx.fillStyle = '#202934';
    ctx.beginPath();
    ctx.roundRect(sx - width / 2, sy - 51, width, 24, 5);
    ctx.fill();
    ctx.fillStyle = '#ebeff5';
    ctx.fillText(label, sx, sy - 39);
  }
  if (cells) drawScale(ctx, cells.peak, w, h);
}
