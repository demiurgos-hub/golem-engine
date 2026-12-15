import { useState } from 'react';
import { useInspector } from '../../hooks/useInspector';
import { EMPTY_FILTERS, hasActiveFilters, typeNameMatcher } from '../../lib/filters';
import { Dialog, Icon, Marker, Search } from '../Controls';
import { ExportButton } from '../export/ExportButton';

function TypeMenu({ close }: { close: () => void }) {
  const { filters, setFilters, counts, marker, defaults, typesRef } = useInspector();
  const [query, setQuery] = useState('');
  const [selectedOnly, setSelectedOnly] = useState(false);
  const selected = new Set(filters.typeNames);
  const names = [...new Set([...defaults.keys(), ...counts.keys(), ...selected])].sort();
  const matches = typeNameMatcher(query);
  const visible = names.filter((name) => (!selectedOnly || selected.has(name)) && matches(name));
  const apply = (typeNames: string[]) => {
    if (!typeNames.length) setSelectedOnly(false);
    setFilters({ ...filters, typeNames });
  };
  return <Dialog anchor={typesRef.current} className="popup types-popup" title="Filter types" close={close}>
    <header className="bar">
      <h3>Entity types</h3><div className="grow" />
      <button id="type-count" disabled={!selected.size} aria-pressed={selectedOnly} className={selectedOnly ? 'active' : ''}
        onClick={() => setSelectedOnly(!selectedOnly)}>{selected.size ? selected.size + ' selected' : 'All types'}</button>
    </header>
    <Search label="Find types…" value={query} onChange={setQuery} />
    <div id="type-list">
      {!!query.trim() && visible.some((name) => !selected.has(name)) &&
        <button className="link" onClick={() => apply([...new Set([...selected, ...visible])])}>Select {visible.length} matching</button>}
      {visible.map((name) => {
        const on = selected.has(name);
        return <button key={name} className={'choice' + (on ? ' checked' : '')} role="checkbox" aria-checked={on}
          onClick={() => apply(on ? filters.typeNames.filter((n) => n !== name) : [...selected, name])}>
          <span className="check"><Icon name="check" size={12} /></span><Marker style={marker(name)} />
          <span className="truncate" title={name}>{name}</span><div className="grow" /><small>{counts.get(name) ?? 0}</small>
        </button>;
      })}
      {!visible.length && <p className="empty">No matching types</p>}
    </div>
    <div className="type-end">
      <button disabled={!selected.size} onClick={() => apply([])}>Clear</button><div className="grow" />
      <button className="primary" onClick={close}>Done</button>
    </div>
  </Dialog>;
}

export function FilterBar() {
  const { spaces, space, changeSpace, defaults, filters, setFilters, filteredEntities, searchRef, typesRef } = useInspector();
  const [open, setOpen] = useState(false);
  const num = filters.typeNames.length;
  return <header id="browse-head">
    <div className="bar">
      <h2>Entities <span className="badge">{filteredEntities.length}</span></h2>
      <div className="grow" />
      {filteredEntities.length > 0 && hasActiveFilters(filters) && <button className="square subtle" aria-label="Clear filters" title="Clear filters"
        // Blurring first could commit an unmatched ID and remove this button before the click.
        onMouseDown={(event) => { if (filters.idPrefix) event.preventDefault(); }}
        onClick={() => setFilters(EMPTY_FILTERS)}><Icon name="close" /></button>}
      <button title="Starred only" aria-label="Starred only" aria-pressed={filters.starredOnly}
        className={'square ' + (filters.starredOnly ? 'favorite' : 'subtle')}
        onClick={() => setFilters({ ...filters, starredOnly: !filters.starredOnly })}><Icon name="star" /></button>
      <ExportButton />
    </div>
    <Search inputRef={searchRef} label="Search type or #ID" value={filters.query} shortcut="/"
      onChange={(query) => setFilters({ ...filters, query, idPrefix: query.trimStart().startsWith('#') })}
      onCommit={filters.idPrefix ? () => setFilters((current) => ({ ...current, idPrefix: false })) : undefined} />
    <div className="filters">
      <button ref={typesRef} className={'outline' + (num ? ' active' : '')} aria-expanded={open} aria-label="Filter types"
        onClick={() => setOpen(true)}>
        <Icon name="filter" />Types <span className="badge">{num || defaults.size}</span><Icon name="down" size={13} />
      </button>
      {spaces.length > 1 && <label className="space-picker">
        <Icon name="layers" /><select aria-label="Active space" value={space ?? ''} onChange={(event) => changeSpace(Number(event.target.value))}>
          {spaces.map((sp) => <option value={sp} key={sp}>Space {sp}</option>)}
        </select>
      </label>}
    </div>
    {open && <TypeMenu close={() => setOpen(false)} />}
  </header>;
}
