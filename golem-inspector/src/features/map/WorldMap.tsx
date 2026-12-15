import { useEffect, useLayoutEffect, useRef, useState, type PointerEvent, type WheelEvent } from 'react';
import { useInspector, useSelectedEntity } from '../../hooks/useInspector';
import { entityLabel, type Plane } from '../../lib/entityTypes';
import { Icon } from '../Controls';
import { paint } from './draw';
import { axisB, DEFAULT_CAMERA, fitCamera, hasPosition, MAX_SCALE, MIN_SCALE, pickEntity, screenToWorld, type Camera } from './projection';

export function WorldMap() {
  const { filteredEntities, selectEntity, plane, setPlane, space, centerRequest, following, setFollowing, marker } = useInspector();
  const entity = useSelectedEntity();
  const canvas = useRef<HTMLCanvasElement>(null);
  const [size, setSize] = useState({ w: 0, h: 0 });
  const { w, h } = size;
  const [showGrid, setGrid] = useState(true);
  const [density, setDensity] = useState(false);
  const [camera, setCamera] = useState(DEFAULT_CAMERA);
  const [cursor, setCursor] = useState<{ x: number; y: number } | null>(null);
  const drag = useRef<{ id: number; x: number; y: number; camera: Camera; moved: boolean } | null>(null);
  const lastCenter = useRef(centerRequest);
  const lastView = useRef<{ plane: Plane; space: number | null } | null>(null);
  const [baseScale, setBaseScale] = useState(DEFAULT_CAMERA.scale);

  useEffect(() => {
    const node = canvas.current!;
    const observer = new ResizeObserver(() => setSize({ w: node.clientWidth, h: node.clientHeight }));
    observer.observe(node);
    // React wheel handlers are passive, so suppress page scrolling here.
    const block = (event: globalThis.WheelEvent) => event.preventDefault();
    node.addEventListener('wheel', block, { passive: false });
    return () => {
      observer.disconnect();
      node.removeEventListener('wheel', block);
    };
  }, []);

  useLayoutEffect(() => {
    if (!w || !h) return;
    let next = camera;
    // Fit a new plane before centering. Only an automatic move on the same plane keeps zoom.
    const planeChanged = lastView.current?.plane !== plane;
    if ((planeChanged || lastView.current?.space !== space) && filteredEntities.some((e) => hasPosition(e, plane))) {
      if (planeChanged || !following) {
        next = fitCamera(filteredEntities, plane, w, h);
        setBaseScale(next.scale);
      }
      lastView.current = { plane, space };
    }
    if (entity && hasPosition(entity, plane) && (following || lastCenter.current !== centerRequest)) {
      next = { ca: entity.position.x, cb: axisB(entity, plane), scale: next.scale };
    }
    lastCenter.current = centerRequest;
    if (next.ca !== camera.ca || next.cb !== camera.cb || next.scale !== camera.scale) {
      setCamera(next);
      return;
    }
    paint(canvas.current!, w, h, camera, plane, filteredEntities, entity, marker, showGrid, density);
  }, [w, h, plane, space, camera, filteredEntities, centerRequest, entity, following, marker, showGrid, density]);

  const fit = () => {
    setFollowing(false);
    const next = fitCamera(filteredEntities, plane, w, h);
    setBaseScale(next.scale);
    setCamera(next);
  };
  const zoom = (factor: number, x = w / 2, y = h / 2) => {
    setCamera((cam) => {
      const scale = Math.min(MAX_SCALE, Math.max(MIN_SCALE, cam.scale * factor));
      if (following) return { ...cam, scale };
      const before = screenToWorld(x, y, cam, w, h);
      return { scale, ca: before.a - (x - w / 2) / scale, cb: before.b - (y - h / 2) / scale };
    });
  };
  const point = (e: PointerEvent | WheelEvent) => {
    const rect = canvas.current!.getBoundingClientRect();
    return { x: e.clientX - rect.left, y: e.clientY - rect.top };
  };
  const move = (e: PointerEvent) => {
    setCursor(point(e));
    const start = drag.current;
    if (!start || start.id !== e.pointerId) return;
    const dx = e.clientX - start.x;
    const dy = e.clientY - start.y;
    if (!start.moved && Math.hypot(dx, dy) < 5) return;
    if (!start.moved && following) setFollowing(false);
    start.moved = true;
    const { ca, cb, scale } = start.camera;
    setCamera({ ca: ca - dx / scale, cb: cb - dy / scale, scale });
  };
  const up = (e: PointerEvent) => {
    const start = drag.current;
    if (!start || start.id !== e.pointerId) return;
    drag.current = null;
    if (start.moved) return;
    const p = point(e);
    const world = screenToWorld(p.x, p.y, camera, w, h);
    selectEntity(pickEntity(filteredEntities, plane, world.a, world.b, camera)?.id ?? null);
  };
  const world = cursor && screenToWorld(cursor.x, cursor.y, camera, w, h);
  const hovered = world && !drag.current && pickEntity(filteredEntities, plane, world.a, world.b, camera);
  return <>
    <header id="map-head">
      <h2><Icon name="map" /><span>World map</span></h2>
      <div className="grow" />
      <button className={density ? 'active' : ''} title="Density by visible map cell" aria-label="Density overlay" aria-pressed={density}
        onClick={() => setDensity(!density)}><Icon name="density" /><span>Density</span></button>
      <button className={'square' + (showGrid ? ' active' : '')} title="Toggle grid" aria-label="Toggle grid"
        aria-pressed={showGrid} onClick={() => setGrid(!showGrid)}><Icon name="grid" /></button>
      <div className="planes" role="group" aria-label="Map plane">{(['xz','xy'] as const).map((p) =>
        <button key={p} className={plane === p ? 'on' : ''} aria-pressed={plane === p} onClick={() => setPlane(p)}>{p.toUpperCase()}</button>)}</div>
    </header>
    <div id="viewport">
      <canvas id="surface" aria-label="Entity map" ref={canvas}
        onWheel={(e) => { const p = point(e); zoom(e.deltaY > 0 ? 0.9 : 1.1, p.x, p.y); }}
        onPointerDown={(e) => {
          if (!e.isPrimary || e.button !== 0) return;
          e.currentTarget.setPointerCapture(e.pointerId);
          drag.current = { id: e.pointerId, x: e.clientX, y: e.clientY, camera, moved: false };
        }}
        onPointerMove={move} onPointerUp={up}
        onPointerLeave={() => setCursor(null)} onPointerCancel={() => { drag.current = null; }} />
      {hovered && cursor && hovered.id !== entity?.id &&
        <span id="hover" style={{ left: Math.max(4, Math.min(cursor.x + 12, w - 165)), top: Math.max(cursor.y - 36, 4) }}>
          {entityLabel(hovered)}
        </span>}
      {following && entity && <button className="follow-badge" title="Stop following" onClick={() => setFollowing(false)}>
        <Icon name="focus" /><span className="truncate">Following {entityLabel(entity)}</span><Icon name="close" size={14} />
      </button>}
      <div className={'hud' + (density ? ' with-density' : '')}>
        {world && <span id="cursor">X {world.a.toFixed(2)} · {plane === 'xz' ? 'Z' : 'Y'} {world.b.toFixed(2)}</span>}
      </div>
      <div className="zoom float-bar">
        <button className="square" title="Zoom out" aria-label="Zoom out" onClick={() => zoom(0.8)}><Icon name="minus" /></button>
        <span id="percent">{Math.round(camera.scale / baseScale * 100)}%</span>
        <button className="square" title="Zoom in" aria-label="Zoom in" onClick={() => zoom(1.25)}><Icon name="plus" /></button>
        <div className="divider" />
        <button className="square" aria-label="Fit map" title="Fit map" onClick={fit}><Icon name="fit" /></button>
      </div>
    </div>
  </>;
}
