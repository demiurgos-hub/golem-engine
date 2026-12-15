import { useEffectEvent, useLayoutEffect, useRef, useState, type KeyboardEvent } from 'react';
import { useInspector } from '../../hooks/useInspector';
import { entityLabel } from '../../lib/entityTypes';
import { EMPTY_FILTERS, hasActiveFilters } from '../../lib/filters';
import { FilterBar } from '../filters/FilterBar';
import { Icon, Marker } from '../Controls';

const ROW = 44;
const OVERSCAN = 5;

export function EntityList() {
  const { selectedId, selectEntity, stars, toggleStar, marker, filteredEntities: rows, setFilters, filters, space, ready } = useInspector();
  const ref = useRef<HTMLDivElement>(null);
  const [top, setTop] = useState(0);
  const [height, setHeight] = useState(500);
  const selected = selectedId === null ? -1 : rows.findIndex((e) => e.id === selectedId);
  const start = Math.max(0, Math.floor(Math.min(top, rows.length * ROW - height) / ROW) - OVERSCAN);
  const end = start + Math.ceil(height / ROW) + OVERSCAN * 2 + 1;

  useLayoutEffect(() => {
    const node = ref.current!;
    const observer = new ResizeObserver(() => setHeight(node.clientHeight));
    observer.observe(node);
    return () => observer.disconnect();
  }, []);
  const reveal = (index: number) => {
    const node = ref.current!;
    if (index < 0) return;
    if (index * ROW < node.scrollTop || (index + 1) * ROW > node.scrollTop + node.clientHeight) {
      node.scrollTop = index * ROW - node.clientHeight / 2;
      setTop(node.scrollTop);
    }
  };
  // Read the latest row index without scrolling on every insertion or removal.
  const revealSelection = useEffectEvent(() => reveal(selected));
  useLayoutEffect(() => {
    const node = ref.current!;
    node.scrollTop = 0;
    setTop(node.scrollTop);
  }, [filters, space]);
  useLayoutEffect(() => {
    if (selectedId !== null) revealSelection();
  }, [selectedId, filters, space]);

  const navigate = (event: KeyboardEvent) => {
    const keys: Record<string, number> = {
      ArrowDown: selected + 1, ArrowUp: selected - 1, Home: 0, End: rows.length - 1,
      PageDown: selected + Math.floor(height / ROW), PageUp: selected - Math.floor(height / ROW),
    };
    const next = keys[event.key];
    if (next === undefined || !rows.length) return;
    event.preventDefault();
    ref.current?.focus({ preventScroll: true });
    const index = Math.max(0, Math.min(rows.length - 1, next));
    if (index === selected) reveal(index);
    selectEntity(rows[index]!.id);
  };

  return <aside id="browser">
    <FilterBar />
    <div id="rows" ref={ref} onScroll={(e) => setTop(e.currentTarget.scrollTop)}
      onKeyDown={navigate} tabIndex={0} role="group" aria-label="Entities, use arrow keys to select">
      <div style={{ height: rows.length * ROW, position: 'relative' }}>
        {rows.slice(start, end).map((e, offset) => {
          const on = selectedId === e.id;
          const starred = stars.has(e.id);
          const title = entityLabel(e);
          return <div key={e.id} className={'row' + (on ? ' selected' : '')} style={{ top: (start + offset) * ROW, height: ROW }}>
            <button className="select-row" tabIndex={on ? 0 : -1} aria-pressed={on} title={title} onClick={() => selectEntity(e.id)}>
              <Marker style={marker(e.typeName)} tile />
              <span className="row-name">{e.typeName} <small>#{e.id}</small></span>
            </button>
            <button className={'square ' + (starred ? 'favorite' : 'row-star')} tabIndex={on ? 0 : -1} aria-pressed={starred} disabled={!ready}
              aria-label={(starred ? 'Unstar ' : 'Star ') + title} onClick={() => toggleStar(e.id)}><Icon name="star" size={15} /></button>
          </div>;
        })}
      </div>
      {!rows.length && <div className="empty">{ready ? 'No matching entities' : 'Waiting for entities…'}
        {hasActiveFilters(filters) &&
          <button className="outline" onClick={() => setFilters(EMPTY_FILTERS)}>Clear filters</button>}
      </div>}
    </div>
  </aside>;
}
