import { useEffect, useEffectEvent, useState } from 'react';
import { Dialog, DialogHeader, Icon } from './features/Controls';
import { DebugPanel } from './features/debug/DebugPanel';
import { EntityDetail } from './features/detail/EntityDetail';
import { EntityList } from './features/list/EntityList';
import { WorldMap } from './features/map/WorldMap';
import { StateOverlay } from './features/status/StateOverlay';
import { StatusBar, LiveStatus } from './features/status/StatusBar';
import { TargetPicker } from './features/targets/TargetPicker';
import { LoginGate } from './features/auth/LoginGate';
import { TypeAppearance } from './features/appearance/TypeAppearance';
import { AuthProvider } from './hooks/useAuth';
import { InspectorProvider, useConnectionStore, useInspector, useSelectedEntity } from './hooks/useInspector';

const shortcuts = [
  ['/', 'Search entities'], ['T', 'Filter types'], ['↑ / ↓', 'Select in the entity list'], ['F', 'Center selection'],
  ['Shift + F', 'Toggle Follow'], ['?', 'Keyboard shortcuts'], ['Esc', 'Close the current panel'],
];

function Workbench() {
  const { client, ready, notice, defaults, searchRef, typesRef, center, setFollowing, following, selectedTarget, selectedTargetId } = useInspector();
  const entity = useSelectedEntity();
  const conn = useConnectionStore();
  const [debug, setDebug] = useState(false);
  const [help, setHelp] = useState(false);
  const [editing, setEditing] = useState<string | null>(null);
  const handleKey = useEffectEvent((event: KeyboardEvent) => {
    if (event.defaultPrevented || event.ctrlKey || event.metaKey || event.altKey || event.isComposing ||
        document.querySelector('dialog[open]')) return;
    if (event.target instanceof HTMLElement && (event.target.isContentEditable || event.target.matches('input,textarea,select'))) {
      if (event.key === 'Escape') event.target.blur();
      return;
    }
    const key = event.key.toLowerCase();
    if (key === '/') searchRef.current?.focus();
    else if (key === 't') { typesRef.current?.focus(); typesRef.current?.click(); }
    else if (key === 'f' && entity && ready) {
      if (event.shiftKey) setFollowing(!following);
      else center();
    } else if (key === '?') setHelp(true);
    else if (key === 'escape' && debug) setDebug(false);
    else return;
    event.preventDefault();
  });
  useEffect(() => {
    const listener = (e: KeyboardEvent) => { if (!e.repeat) handleKey(e); };
    window.addEventListener('keydown', listener);
    return () => window.removeEventListener('keydown', listener);
  }, []);

  return <div className="workbench">
    <header id="top">
      <div className="brand">
        <img src="/golem-logo.png" width="32" height="32" alt="Golem Engine" />
        <span>Golem <b>Inspector</b></span>
      </div>
      <div className="divider" />
      <TargetPicker />
      <LiveStatus />
      <div className="grow" />
      <span className="telemetry" title="Incoming messages per second"><Icon name="pulse" size={18} /> {conn.updateRate}/s</span>
      <button className="outline square" title="Resync" aria-label="Resync" disabled={!selectedTargetId || conn.status !== 'connected'} onClick={client.resync}>
        <Icon name="refresh" />
      </button>
      <button className="outline appearance-button" title="Type appearance" aria-label="Type appearance"
        disabled={!selectedTarget || !defaults.size} onClick={() => setEditing(entity?.typeName ?? defaults.keys().next().value ?? null)}>
        <Icon name="palette" /><span>Type appearance</span>
      </button>
      <button className="square subtle" aria-label="Keyboard shortcuts" title="Keyboard shortcuts (?)" onClick={() => setHelp(true)}><Icon name="keyboard" /></button>
    </header>
    <main key={selectedTargetId}>
      <EntityList />
      <section id="world"><WorldMap /><StateOverlay /></section>
      <EntityDetail edit={setEditing} />
    </main>
    {debug && <DebugPanel />}
    <StatusBar debugOpen={debug} onToggleDebug={() => setDebug(!debug)} />
    {notice && <div role="status" id="toast" className="visible">{notice}</div>}
    {help && <Dialog title="Keyboard shortcuts" close={() => setHelp(false)}>
      <DialogHeader title="Keyboard shortcuts" close={() => setHelp(false)} />
      <div className="modal-body">{shortcuts.map(([key, name]) =>
        <div className="pair" key={key}>{name}<kbd>{key}</kbd></div>)}</div>
    </Dialog>}
    {editing && selectedTarget && defaults.size > 0 &&
      <TypeAppearance key={selectedTargetId} initial={editing} close={() => setEditing(null)} />}
  </div>;
}

export function App() {
  return <AuthProvider><LoginGate><InspectorProvider><Workbench /></InspectorProvider></LoginGate></AuthProvider>;
}
