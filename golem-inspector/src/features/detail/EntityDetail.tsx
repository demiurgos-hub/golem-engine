import { useMemo, useState } from 'react';
import { useEntityStore, useInspector, useSelectedEntity } from '../../hooks/useInspector';
import { fullState } from '../../lib/export';
import { decodeEntity, readVarintField } from '../../protocol/decode';
import { entityByTag } from '../../protocol/messages';
import { Dialog, DialogHeader, Icon, Marker } from '../Controls';
import { FieldTree } from './ValueTree';

export function EntityDetail({ edit }: { edit: (name: string) => void }) {
  const entity = useSelectedEntity();
  const { schema } = useEntityStore();
  const { marker, stars, toggleStar, setFollowing, following, center, selectEntity, ready, canUseSnapshot, notify, selectedTarget } = useInspector();
  const schemaEntity = entity ? entityByTag(schema, entity.typeTag) : undefined;
  const decoded = useMemo(
    () => (entity && schema && schemaEntity ? decodeEntity(schema, schemaEntity, entity.fields) : null),
    [entity, schema, schemaEntity],
  );
  const [manualCopy, setManualCopy] = useState('');
  const copy = async (json: boolean) => {
    if (!entity || !schema || !canUseSnapshot()) return;
    let text: string;
    try {
      text = json ? JSON.stringify(fullState(entity, schema), null, 2) : String(entity.id);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Could not decode entity');
      return;
    }
    try {
      await navigator.clipboard.writeText(text);
      notify(json ? 'Copied entity JSON' : 'Copied entity ID');
    } catch {
      setManualCopy(text);
    }
  };
  const starred = entity && stars.has(entity.id);
  const axes = schema?.dimensions === 3 || schemaEntity?.is3d ? ['x', 'y', 'z'] as const : ['x', 'y'] as const;
  const variables = decoded?.fields.filter((f) => f.field.role === 'variable') ?? [];

  return <aside id="detail">
    <header className="bar">
      <h2>Inspector</h2><div className="grow" />
      {entity && <button className="square subtle" title="Clear selection" aria-label="Clear selection"
        onClick={() => selectEntity(null)}><Icon name="close" /></button>}
    </header>
    {!entity ? <div className="empty"><Icon name="focus" size={27} />Select an entity on the map or in the list.</div> :
      <>
        <div className="identity">
          <button className="edit-marker" aria-label="Edit type appearance" title="Edit type appearance"
            disabled={!schemaEntity || !selectedTarget} onClick={() => edit(entity.typeName)}>
            <Marker style={marker(entity.typeName)} tile />
          </button>
          <div className="grow truncate">
            <h2 title={entity.typeName}><span className="truncate">{entity.typeName}</span></h2>
            <div className="id">#{entity.id}
              <button className="square" title="Copy ID" aria-label="Copy ID" onClick={() => copy(false)} disabled={!ready}>
                <Icon name="copy" />
              </button>
            </div>
          </div>
          <button className={'square' + (starred ? ' favorite' : '')} aria-pressed={!!starred} title={starred ? 'Unstar' : 'Star'} disabled={!ready}
            aria-label={starred ? 'Unstar' : 'Star'} onClick={() => toggleStar(entity.id)}><Icon name="star" /></button>
        </div>
        <div className="detail-actions">
          <button className="outline" title="Center (F)" onClick={center}><Icon name="focus" />Center</button>
          <button className={following ? 'active' : 'outline'} aria-pressed={following} title="Toggle Follow (Shift+F)" disabled={!ready}
            onClick={() => setFollowing(!following)}>{following ? 'Following' : 'Follow'}</button>
          <button className="outline" onClick={() => copy(true)} disabled={!ready || !schemaEntity}><Icon name="copy" />Copy JSON</button>
        </div>
        <div className="detail-scroll" key={entity.id}>
          <details className="section" open>
            <summary>Identity</summary>
            <div className="pair">Type tag <b>{schemaEntity?.global && <span className="field-badge">global</span>} {entity.typeTag}</b></div>
            <div className="pair">Space <b>{entity.space}</b></div>
            <div className="pair">Revision <b>{readVarintField(entity.fields, 1000)}</b></div>
          </details>
          <details className="section" open>
            <summary>Position</summary>
            <div className="xyz">{axes.map((axis) => <div key={axis}><span>{axis.toUpperCase()}</span>
              <b title={String(entity.position[axis])}>{entity.position[axis].toFixed(2)}</b></div>)}</div>
          </details>
          <details className="section" open>
            <summary>Fields <span className="badge">{variables.length}</span></summary>
            {decoded ? <FieldTree fields={variables} /> : <p className="muted">Waiting for schema…</p>}
            {decoded && decoded.unknown.length > 0 && <p className="muted">
              Unknown tags {decoded.unknown.map((u) => u.tag + ' (' + u.bytes + ' B)').join(', ')}
            </p>}
          </details>
        </div>
      </>}
    {manualCopy && <Dialog title="Copy manually" close={() => setManualCopy('')}>
      <DialogHeader title="Copy manually" close={() => setManualCopy('')} />
      <div className="modal-body"><p>Clipboard access is unavailable. Select and copy the text below.</p>
        <textarea readOnly value={manualCopy} onFocus={(event) => event.target.select()} /></div>
    </Dialog>}
  </aside>;
}
