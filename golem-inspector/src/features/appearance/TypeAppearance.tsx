import { useState, type CSSProperties } from 'react';
import { useInspector } from '../../hooks/useInspector';
import { markerShapes, swatches, validColor, type EntityShape, type MarkerStyle } from '../../lib/entityTypes';
import { Dialog, DialogHeader, Icon, Marker, Search } from '../Controls';

export function TypeAppearance({ initial, close }: { initial: string; close: () => void }) {
  const { defaults, profile, saveProfile, selectedTarget } = useInspector();
  const [draft, setDraft] = useState(() => new Map(profile));
  const [query, setQuery] = useState('');
  const [selected, setSelected] = useState(initial);
  const [hex, setHex] = useState<string | null>(null);
  const name = defaults.has(selected) ? selected : defaults.keys().next().value!;
  const style = draft.get(name) ?? defaults.get(name)!;
  const names = [...defaults.keys()].filter((n) => n.toLowerCase().includes(query.trim().toLowerCase())).sort();
  const invalid = hex !== null && !validColor.test(hex);
  const change = (patch: Partial<MarkerStyle> | null) => {
    const next = new Map(draft);
    if (patch) next.set(name, { ...style, ...patch });
    else next.delete(name);
    setDraft(next);
    if (!patch || patch.color) setHex(null);
  };
  return <Dialog title="Type appearance" id="appearance" close={close}>
    <DialogHeader title="Type appearance" close={close} />
    <div className="appearance-body">
      <div className="type-picker">
        <Search label="Find types…" value={query} onChange={setQuery} />
        <div id="appearance-list">
          {names.map((n) => <button key={n} aria-pressed={name === n} onClick={() => { setSelected(n); setHex(null); }}>
            <Marker style={draft.get(n) ?? defaults.get(n)!} />
            <span className="truncate" title={n}>{n}</span>
            <div className="grow" />{draft.has(n) && <span className="custom-dot" title="Customized" />}
          </button>)}
          {!names.length && <div className="empty">No matching types</div>}
        </div>
      </div>
      <div className="marker-editor" style={{ '--chosen': style.color } as CSSProperties}>
        <div className="editor-heading">
          <h3 id="editing-name" className="truncate" title={name}>{name}</h3>
          <button id="reset-marker" disabled={!draft.has(name) && !invalid} onClick={() => change(null)}>
            <Icon name="refresh" size={14} />Reset to default
          </button>
        </div>
        <div className="marker-preview">
          <div><div><Marker style={style} tile /></div><small>Entity list</small></div>
          <div><div><Marker style={style} /></div><small>On map</small></div>
          <div><div id="selected-marker"><Marker style={style} /></div><small>Selected</small></div>
        </div>
        <div className="color-heading">
          <h3>Color</h3>
          <div className="color-input">
            <input id="pick-color" type="color" aria-label="Custom color" value={style.color}
              onChange={(event) => change({ color: event.target.value })} />
            <input id="marker-hex" aria-label="Hex color" value={hex ?? style.color} aria-invalid={invalid || undefined}
              maxLength={7} spellCheck={false} onChange={(event) => {
                const value = event.target.value;
                const color = value.startsWith('#') ? value : '#' + value;
                if (validColor.test(color)) change({ color: color.toLowerCase() });
                else setHex(value);
              }} />
          </div>
        </div>
        <div id="swatches">
          {swatches.map((color) => <button key={color} aria-label={color} title={color} aria-pressed={color === style.color}
            style={{ '--swatch': color } as CSSProperties} onClick={() => change({ color })}><Icon name="check" size={14} /></button>)}
        </div>
        <div className="shape-heading"><h3>Symbol</h3><span id="shape-name">{style.shape}</span></div>
        <div id="shape-picker">
          {(Object.keys(markerShapes) as EntityShape[]).map((shape) => <button key={shape} aria-label={shape}
            aria-pressed={shape === style.shape} title={shape} onClick={() => change({ shape })}>
            <svg viewBox="-13 -13 26 26" aria-hidden="true"><path fill="currentColor" fillRule="evenodd" d={markerShapes[shape]} /></svg>
          </button>)}
        </div>
      </div>
    </div>
    <footer className="modal-actions">
      <span id="appearance-status" className="truncate">{invalid ? 'Use a six-digit hex color' : selectedTarget?.labels.project
        ? 'Project · ' + selectedTarget.labels.project : 'Target · ' + selectedTarget?.targetId}</span>
      <button className="outline" onClick={close}>Cancel</button>
      <button className="primary" disabled={invalid} onClick={() => { saveProfile(draft); close(); }}>Save changes</button>
    </footer>
  </Dialog>;
}
