import { useState } from 'react';
import { useEntityStore, useInspector } from '../../hooks/useInspector';
import { exportBlob, type ExportMode } from '../../lib/export';
import { Dialog, DialogHeader, Icon } from '../Controls';

export function ExportButton() {
  const { filteredEntities, ready, canUseSnapshot, space, notify } = useInspector();
  const { schema } = useEntityStore();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const disabled = !ready || !schema || !filteredEntities.length || busy;
  const close = () => setOpen(false);
  const download = async (mode: ExportMode) => {
    if (disabled || !canUseSnapshot()) return;
    close();
    setBusy(true);
    try {
      const blob = await exportBlob(filteredEntities, schema, mode);
      const link = document.createElement('a');
      link.href = URL.createObjectURL(blob);
      link.download = 'golem-space-' + space + (mode === 'full' ? '-full' : '-summary') + (mode === 'csv' ? '.csv' : '.json');
      link.click();
      setTimeout(() => URL.revokeObjectURL(link.href), 30000);
      notify('Exported ' + filteredEntities.length + ' entities from Space ' + space);
    } catch (error) {
      notify(error instanceof Error ? error.message : 'Export failed');
    } finally {
      setBusy(false);
    }
  };
  return <>
    <button className="square subtle" aria-label="Export" title={busy ? 'Exporting…' : 'Export filtered results'}
      disabled={disabled} onClick={() => setOpen(true)}><Icon name="download" /></button>
    {open && <Dialog title="Export entities" close={close}>
      <DialogHeader title="Export entities" close={close} />
      <div className="modal-body">
        <p>{ready ? filteredEntities.length + ' matching entities in Space ' + space : 'Waiting for a complete snapshot…'}</p>
        <div className="pair">Summary<div>
          <button disabled={disabled} className="outline" onClick={() => download('csv')}>CSV</button>{' '}
          <button disabled={disabled} className="outline" onClick={() => download('summary')}>JSON</button>
        </div></div>
        <div className="pair">Full state<button className="primary" disabled={disabled} onClick={() => download('full')}>Full JSON</button></div>
        <p className="note">Full state includes all decoded variables, including owner-only fields.</p>
      </div>
    </Dialog>}
  </>;
}
