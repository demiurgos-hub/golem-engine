import { useMemo, useRef, useState } from 'react';
import { filterTargets, groupTargets, labelKeys, targetName } from '../../api/targets';
import { useInspector } from '../../hooks/useInspector';
import { Dialog, Icon, Search } from '../Controls';

const GROUP_KEY_STORAGE = 'golem-inspector.groupBy';

function loadGroupKey(): string {
  try {
    return localStorage.getItem(GROUP_KEY_STORAGE) ?? '';
  } catch {
    return '';
  }
}

export function TargetPicker() {
  const { targets, targetsLoading, targetsError, selectedTargetId, selectedTarget, selectTarget } = useInspector();
  const [query, setQuery] = useState('');
  const [groupKey, setGroupKey] = useState(loadGroupKey);
  const anchor = useRef<HTMLButtonElement>(null);
  const [open, setOpen] = useState(false);
  const keys = useMemo(() => labelKeys(targets), [targets]);
  const activeKey = keys.includes(groupKey) ? groupKey : '';
  const groups = useMemo(() => groupTargets(filterTargets(targets, query), activeKey || null), [targets, query, activeKey]);
  const name = selectedTarget ? targetName(selectedTarget) : targetsLoading ? 'Loading…' : 'Select target';

  return <>
    <button className="target" aria-label={'Switch target, ' + name} title={targetsError ?? selectedTargetId ?? name}
      ref={anchor} aria-expanded={open} onClick={() => { setOpen(true); setQuery(''); }}>
      <Icon name="server" /><span className="truncate">{targetsError ? 'Target list unavailable' : name}</span><Icon name="down" size={13} />
    </button>
    {open && <Dialog anchor={anchor.current} className="popup targets" title="Switch target" close={() => setOpen(false)}>
      <Search label="Search targets or labels…" value={query} onChange={setQuery} />
      {keys.length > 0 && <label className="pair">Group by
        <select value={activeKey} onChange={(e) => {
          setGroupKey(e.target.value);
          try { localStorage.setItem(GROUP_KEY_STORAGE, e.target.value); } catch { /* Optional preference */ }
        }}>
          <option value="">None</option>
          {keys.map((key) => <option key={key} value={key}>{key}</option>)}
        </select>
      </label>}
      {targetsError && <p className="danger">{targetsError}</p>}
      {!groups.some((g) => g.targets.length) && <p className="empty">No matching targets</p>}
      {groups.map((group) => <div key={group.key}>
        {group.key && <h4>{group.key}</h4>}
        {group.targets.map((t) => <button key={t.targetId} className={'choice' + (t.targetId === selectedTargetId ? ' checked' : '')}
          onClick={() => { selectTarget(t.targetId); setOpen(false); }}>
          <span className="truncate" title={t.targetId}>{targetName(t)}{t.targetId !== targetName(t) && ' · ' + t.targetId}</span>
          <div className="grow" /><small>{!t.connected ? 'Offline' : t.ready ? t.entityCount + ' entities' : t.observeState} · {t.viewerCount} viewing</small>
        </button>)}
      </div>)}
    </Dialog>}
  </>;
}
