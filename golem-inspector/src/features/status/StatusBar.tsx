import { useAuth } from '../../hooks/useAuth';
import { useConnectionStore, useEntityStore, useInspector } from '../../hooks/useInspector';
import { ObserveState } from '../../protocol/messages';
import { Icon } from '../Controls';

const OBSERVE_NAMES: Record<number, string> = { [ObserveState.Idle]: 'idle', [ObserveState.Starting]: 'starting', [ObserveState.Ready]: 'ready' };

export function LiveStatus() {
  const conn = useConnectionStore();
  const entity = useEntityStore();
  const { ready, selectedTarget } = useInspector();
  const label = conn.status === 'protocol_error' ? 'Protocol error' :
    conn.status !== 'connected' ? conn.status :
    entity.needsResync ? 'Resyncing' : entity.snapshotProgress ? 'Snapshot' :
    selectedTarget?.connected === false || (!entity.agentConnected && entity.statusEntityCount !== null) ? 'Offline' :
    ready ? 'Live' : 'Waiting';
  return <span className={ready ? 'lamp' : 'lamp held'} title={label}>{label}</span>;
}

export function StatusBar({ debugOpen, onToggleDebug }: { debugOpen: boolean; onToggleDebug: () => void }) {
  const conn = useConnectionStore();
  const entity = useEntityStore();
  const { filteredEntities, spaceCount, space, selectedTarget } = useInspector();
  const { session, logout } = useAuth();
  const observe = OBSERVE_NAMES[entity.observeState] ?? selectedTarget?.observeState ?? '—';

  return <footer id="status">
    <span className="stat"><i />Hub {conn.status === 'connected' ? 'connected' : conn.status}</span>
    {conn.latencyMs != null && <span className="stat">RTT <b>{conn.latencyMs} ms</b></span>}
    <span className="stat">Tick <b>{entity.tick}</b></span>
    <span className="stat">Seq <b>{entity.hasSeq ? entity.seq : '—'}</b></span>
    <span className="stat">Epoch <b>{entity.epoch}</b></span>
    <span className="stat">{selectedTarget?.viewerCount ?? 0} viewing</span>
    <span className="stat" title={'Server ' + (entity.agentConnected ? 'up' : 'down') + ' · ' + observe + ' · ' + (selectedTarget?.engineVersion ?? '')}>
      Target total <b>{entity.statusEntityCount ?? entity.entities.size}</b>
    </span>
    <div className="grow" />
    <span className="readout">{space !== null && 'Space ' + space + ' · '}{filteredEntities.length} / {spaceCount} entities</span>
    <button aria-pressed={debugOpen} onClick={onToggleDebug} aria-label="Protocol log"><Icon name="log" /><span>Protocol log</span></button>
    {session && !session.authDisabled && <button onClick={() => void logout()}>Log out</button>}
  </footer>;
}
