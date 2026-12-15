import { flushSync } from 'react-dom';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { App } from './App';
import { InspectorHub } from './test/inspectorHub';
import './index.css';

let hub: InspectorHub;
let root: Root;
let host: HTMLElement;
const originalUrl = location.href;
const mines = 'golem-inspector.appearance.v1.project.Mines';
const ocean = 'golem-inspector.appearance.v1.project.Ocean';

function element<T extends HTMLElement = HTMLElement>(selector: string) {
  const node = host.querySelector<T>(selector);
  if (!node) throw new Error('Missing ' + selector);
  return node;
}
const button = (label: string) => element<HTMLButtonElement>(`button[aria-label="${label}"]`);
const click = (node: HTMLElement) => flushSync(() => node.click());
const save = () => element<HTMLButtonElement>('#appearance .primary');
const appearance = () => click(button('Type appearance'));
const star = () => click(button('Star Actor #1042'));
const select = () => click(element('.select-row[title="Actor #1042"]'));
const follow = () => click(element('[title^="Toggle Follow"]'));
const poll = async () => {
  await vi.advanceTimersByTimeAsync(2000);
  await new Promise(requestAnimationFrame);
};

beforeEach(async () => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
  hub = new InspectorHub();
  hub.install();
  host = document.createElement('div');
  host.style.height = '100vh';
  document.body.appendChild(host);
  root = createRoot(host);
  flushSync(() => root.render(<App />));
  await vi.waitFor(() => expect(hub.subscriptions).toEqual(['one']));
  flushSync(() => { hub.schema(); hub.snapshot(); });
  expect(button('Type appearance').disabled).toBe(false);
});

afterEach(() => {
  root.unmount();
  host.remove();
  history.replaceState(null, '', originalUrl);
  localStorage.removeItem(mines);
  localStorage.removeItem(ocean);
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

it('keeps one workspace through automatic, manual and missing target transitions', async () => {
  appearance();
  hub.targets = ['two'];
  await poll();
  expect(host.querySelectorAll('main')).toHaveLength(1);
  expect(host.querySelector('dialog')).toBeNull();
  expect(element('#toast').textContent).toContain('discarded');
  flushSync(() => { hub.schema(2); hub.snapshot(); });
  expect(host.querySelectorAll('#surface')).toHaveLength(1);
  expect(host.querySelector('#appearance')).toBeNull();
  hub.targets = ['two', 'one'];
  await poll();
  appearance();
  // Dispatch a target change while the editor is mounted, as with a registry update.
  click(button('Switch target, two'));
  click(element('.targets [title="one"]'));
  expect(host.querySelectorAll('main')).toHaveLength(1);
  expect(host.querySelector('#appearance')).toBeNull();
  expect(new URL(location.href).searchParams.get('targetId')).toBe('one');
  hub.targets = [];
  await poll();
  expect(new URL(location.href).searchParams.has('targetId')).toBe(false);
  expect(hub.subscriptions).toEqual(['one', 'two', 'one']);
});

it('discards stale drafts and uses the new project before the registry poll catches up', () => {
  const saved = JSON.stringify({ Actor: { shape: 'diamond', color: '#0080ff' } });
  localStorage.setItem(ocean, saved);
  appearance();
  click(button('heart'));
  const staleSave = save();
  flushSync(() => {
    hub.resync('slow_consumer');
    hub.schema(2, 'Ocean');
    hub.snapshot();
    staleSave.click();
  });
  expect(host.querySelector('#appearance')).toBeNull();
  expect(element('#toast').textContent).toContain('discarded');
  expect(localStorage.getItem(mines)).toBeNull();
  expect(localStorage.getItem(ocean)).toBe(saved);
  appearance();
  expect(element('#appearance-status').textContent).toContain('Ocean');
  expect(button('diamond').getAttribute('aria-pressed')).toBe('true');
  click(button('heart'));
  click(save());
  expect(JSON.parse(localStorage.getItem(ocean)!).Actor.shape).toBe('heart');
  expect(localStorage.getItem(mines)).toBeNull();
});

it('preserves the draft during resync, guards Save and supports Cancel and Reset', () => {
  const opener = button('Type appearance');
  opener.focus();
  appearance();
  click(button('heart'));
  flushSync(() => { hub.resync('slow_consumer'); hub.schema(); });
  expect(save().disabled).toBe(true);
  expect(button('heart').getAttribute('aria-pressed')).toBe('true');
  flushSync(() => hub.snapshot());
  click(save());
  expect(document.activeElement).toBe(opener);
  expect(JSON.parse(localStorage.getItem(mines)!).Actor.shape).toBe('heart');
  appearance();
  click(element('#reset-marker'));
  click(element('#appearance .modal-actions .outline'));
  appearance();
  expect(button('heart').getAttribute('aria-pressed')).toBe('true');
  click(element('#reset-marker'));
  click(save());
  expect(JSON.parse(localStorage.getItem(mines)!)).toEqual({});
});

it('isolates drafts when a legacy registry changes projects', async () => {
  flushSync(() => { hub.schema(0); hub.snapshot(); });
  appearance();
  click(button('heart'));
  hub.project = 'Ocean';
  await poll();
  expect(host.querySelector('#appearance')).toBeNull();
  expect(localStorage.getItem(ocean)).toBeNull();
  expect(localStorage.getItem(mines)).toBeNull();
});

it.each(['disconnect', 'agent offline', 'agent_replaced', 'agent_reconnected', 'stale_agent', 'agent_offline', 'lost notice'])(
  'clears tracking, starred only and drafts after %s', (reason) => {
    star();
    click(button('Starred only'));
    select();
    follow();
    appearance();
    click(button('heart'));
    flushSync(() => {
      if (reason === 'disconnect') hub.socket.onclose?.(new CloseEvent('close'));
      else if (reason === 'agent offline') hub.status(false);
      else if (reason === 'lost notice') { hub.resync('slow_consumer'); hub.schema(2); }
      else hub.resync(reason);
    });
    expect(element('#toast').textContent).toContain('discarded');
    expect(host.querySelector('#appearance')).toBeNull();
    expect(button('Starred only').getAttribute('aria-pressed')).toBe('false');
    if (reason === 'disconnect') return;
    flushSync(() => { hub.schema(2); hub.snapshot(); });
    expect(button('Star Actor #1042').getAttribute('aria-pressed')).toBe('false');
    expect(host.querySelector('.follow-badge, .row.selected, #appearance')).toBeNull();
  },
);

it('preserves stars and Follow on manual resync and queue overflow within one registration', () => {
  star();
  click(button('Starred only'));
  select();
  follow();
  click(button('Resync'));
  flushSync(() => hub.snapshot());
  expect(element('.follow-badge').textContent).toContain('1042');
  flushSync(() => { hub.resync('slow_consumer'); hub.schema(); hub.snapshot([1n, 1042n]); });
  expect(element('.follow-badge').textContent).toContain('1042');
  expect(button('Unstar Actor #1042').getAttribute('aria-pressed')).toBe('true');
  expect(host.querySelectorAll('.row')).toHaveLength(1);
  expect(hub.subscriptions).toEqual(['one']);
});

it('shows returning entities after the browser reconnects', async () => {
  star();
  click(button('Starred only'));
  flushSync(() => hub.socket.onclose?.(new CloseEvent('close')));
  await vi.waitFor(() => expect(hub.subscriptions).toEqual(['one', 'one']));
  flushSync(() => { hub.schema(); hub.snapshot([1n, 1042n]); });
  expect(host.querySelectorAll('.row')).toHaveLength(2);
  expect(button('Starred only').getAttribute('aria-pressed')).toBe('false');
});

it('blocks stale copy and export actions between schema and snapshot', () => {
  const clipboard = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue();
  const download = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
  flushSync(() => { hub.schema(0); hub.snapshot(); });
  select();
  const copy = element<HTMLButtonElement>('.detail-actions button:last-child');
  click(button('Export'));
  const full = element<HTMLButtonElement>('dialog .primary');
  flushSync(() => {
    hub.schema(0, '', 'temperature');
    copy.click();
    full.click();
  });
  expect(clipboard).not.toHaveBeenCalled();
  expect(download).not.toHaveBeenCalled();
  expect(button('Export').disabled).toBe(true);
  expect(full.disabled).toBe(true);
  flushSync(() => { hub.resync('agent_replaced'); hub.snapshot(); });
  expect(host.querySelector('dialog')).toBeNull();
  select();
  click(element('.detail-actions button:last-child'));
  expect(JSON.parse(clipboard.mock.calls[0]![0]).variables).toEqual({ temperature: 5 });
});

it('downloads every filtered entity from the original snapshot while live batches arrive', async () => {
  const ids = Array.from({ length: 1500 }, (_, i) => BigInt(i + 1));
  flushSync(() => { hub.snapshot([...ids, 1501n]); hub.batch([], [], [[1501n, 1]]); });
  expect(host.querySelectorAll('.row').length).toBeLessThan(1500);
  const url = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:download');
  const download = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
  click(button('Export'));
  click(element('dialog .primary'));
  flushSync(() => hub.batch([1502n], [1499n], [[1500n, 1]]));
  await vi.waitFor(() => expect(download).toHaveBeenCalledOnce());
  const data = JSON.parse(await (url.mock.calls[0]![0] as Blob).text());
  expect(data.map((row: { id: string }) => row.id)).toEqual(ids.map(String));
  expect(data[1499]).toMatchObject({ space: 0, variables: { hp: 5 }, revision: '9007199254740993' });
});
