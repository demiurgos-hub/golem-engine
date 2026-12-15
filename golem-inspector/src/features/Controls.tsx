import { useLayoutEffect, useRef, type ReactNode, type Ref } from 'react';
import { darkMarker, darkOutline, markerShapes, type EntityShape, type MarkerStyle } from '../lib/entityTypes';

const icons = {
  down: 'm6 9 6 6 6-6', right: 'm9 6 6 6-6 6', up: 'm6 15 6-6 6 6',
  close: 'M6 6l12 12M6 18 18 6', plus: 'M5 12h14M12 5v14', minus:'M5 12h14',
  search: 'M18 10.5a7.5 7.5 0 1 1-15 0 7.5 7.5 0 0 1 15 0ZM16 16l5 5',
  filter: 'M3 5h18l-7 8v5l-4 2v-7Z',
  star: 'm12 2.8 2.9 6 6.7.9-4.9 4.7 1.2 6.6-5.9-3.1L6.1 21l1.2-6.6-4.9-4.7 6.7-.9Z',
  layers:'m12 3 10 5-10 5L2 8ZM2 12l10 5 10-5M2 16l10 5 10-5',
  server:'M3 4h18v6H3zM3 14h18v6H3zM6 7h.5M6 17h.5M10 7h.5M10 17h.5',
  map:'m2 6 7-3 6 3 7-3v15l-7 3-6-3-7 3ZM9 3v15m6-12v15',
  fit:'M4 9V4h5m6 0h5v5m0 6v5h-5m-6 0H4v-5',
  focus:'M19 12a7 7 0 1 1-14 0 7 7 0 0 1 14 0ZM12 2v5m0 10v5M2 12h5m10 0h5',
  copy: 'M8 8h12v13H8zM4 16V3h12',
  refresh:'M20 5v6h-6M4 19v-6h6M5 8a8 8 0 0 1 15 3M4 13a8 8 0 0 0 15 3',
  pulse:'M2 12h5l3-9 4 18 3-9h5',
  log:'m4 6 6 6-6 6m9 0h7',
  grid:'M4 4h16v16H4zm0 8h16M12 4v16', check:'m4 12 5 5L20 6',
  palette:'M12 3a9 9 0 1 0 0 18h1a2 2 0 0 0 1.5-3.4A2.2 2.2 0 0 1 16 14h2a3 3 0 0 0 3-3c0-4.4-4.1-8-9-8ZM7 11h.5m2-4h.5m4.5 0h.5m2 3h.5M7 15h.5',
  keyboard:'M2 5h20v14H2zm4 4h.3m3.7 0h.3m3.7 0h.3m3.7 0h.3M7 12h.3m4.7 0h.3m4.7 0h.3M8 15h8',
  download: 'M12 3v12m-5-5 5 5 5-5M4 16v5h16v-5',
  density: 'M2 12a10 10 0 1 0 20 0a10 10 0 1 0-20 0M6 12a6 6 0 1 0 12 0a6 6 0 1 0-12 0M10 12a2 2 0 1 0 4 0a2 2 0 1 0-4 0',
};

export function Icon({ name, size = 16 }: { name: keyof typeof icons; size?: number }) {
  return <svg aria-hidden="true" className={'i i-' + name} width={size} height={size} viewBox="0 0 24 24"
    fill="none" stroke="currentColor" strokeWidth="1.75" strokeLinecap="round" strokeLinejoin="round">
    <path d={icons[name]} />
  </svg>;
}

export function ShapeIcon({ shape, dark = false }: { shape: EntityShape; dark?: boolean }) {
  return <svg viewBox="-13 -13 26 26" aria-hidden="true" stroke={dark ? darkOutline : undefined}>
    <path fill="currentColor" fillRule="evenodd" d={markerShapes[shape]} />
  </svg>;
}

export function Marker({ style, tile = false }: { style: MarkerStyle; tile?: boolean }) {
  return <span aria-hidden="true" className={'symbol' + (tile ? ' tile' : '')} style={{ color: style.color }}>
    <ShapeIcon shape={style.shape} dark={darkMarker(style.color)} />
  </span>;
}

export function Search({ label, value, onChange, onCommit, inputRef, shortcut }: {
  label: string; value: string; onChange: (q: string) => void; inputRef?: Ref<HTMLInputElement>; shortcut?: string;
  onCommit?: () => void;
}) {
  const hint = onCommit && value.trimStart().startsWith('#') ? 'Press Enter or leave search for an exact ID match' : undefined;
  return <label className="search"><Icon name="search" />
    <input type="search" aria-label={label} aria-description={hint} placeholder={label} value={value}
      onBlur={onCommit} onKeyDown={(e) => { if (e.key === 'Enter' && !e.nativeEvent.isComposing) onCommit?.(); }}
      onChange={(e) => onChange(e.target.value)} ref={inputRef} />
    {hint ? <kbd title={hint}>↵ Exact</kbd> : shortcut && <kbd>{shortcut}</kbd>}
  </label>;
}

export function Dialog({ title, children, close, id, anchor, className }: {
  title: string; children: ReactNode; close: () => void; id?: string;
  anchor?: HTMLElement | null; className?: string;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const node = ref.current!;
    node.showModal();
    node.querySelector<HTMLInputElement>('input[type=search]')?.focus();
    const position = () => {
      if (!anchor) return;
      const rect = anchor.getBoundingClientRect();
      node.style.left = Math.max(8, Math.min(rect.left, innerWidth - node.offsetWidth - 8)) + 'px';
      node.style.top = Math.max(8, Math.min(rect.bottom + 5, innerHeight - node.offsetHeight - 8)) + 'px';
    };
    position();
    window.addEventListener('resize', position);
    return () => {
      window.removeEventListener('resize', position);
      node.close();
    };
  }, [anchor]);

  return <dialog id={id} ref={ref} aria-label={title} className={className}
    style={anchor ? { margin: 0 } : undefined}
    onCancel={(event) => { event.preventDefault(); close(); }}
    onClick={(event) => {
      if (event.target !== event.currentTarget) return;
      const r = event.currentTarget.getBoundingClientRect();
      if (event.clientX < r.left || event.clientX > r.right || event.clientY < r.top || event.clientY > r.bottom) close();
    }}>
    {children}
  </dialog>;
}

export function DialogHeader({ title, close }: { title: string; close: () => void }) {
  return <header className="bar"><h2>{title}</h2><div className="grow" />
    <button className="square" aria-label="Close" onClick={close}><Icon name="close" /></button>
  </header>;
}
