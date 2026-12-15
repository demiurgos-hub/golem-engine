import { StrictMode } from 'react';
import { flushSync } from 'react-dom';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { page, userEvent } from 'vitest/browser';
import { App } from './App';
import { darkOutline, markerShapes, swatches } from './lib/entityTypes';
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
const search = () => element<HTMLInputElement>('#browse-head input[type=search]');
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
  flushSync(() => root.render(<StrictMode><App /></StrictMode>));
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

it('closes the editor safely if the hub announces a missing descriptor', () => {
  appearance();
  flushSync(() => hub.send(40, hub.targetHeader().tag(3, 0).varint(1).tag(4, 2).string('Mines')));
  expect(element('.lamp').textContent).toBe('Resyncing');
  expect(host.querySelector('#appearance')).toBeNull();
  expect(element('#toast').textContent).toContain('discarded');
  expect(button('Type appearance').disabled).toBe(true);
});

it('uses the same shapes and contrast rules in the picker, list and map', async () => {
  const canvas = element<HTMLCanvasElement>('#surface');
  await vi.waitFor(() => expect(canvas.width).toBeGreaterThan(300));
  const ctx = canvas.getContext('2d')!;
  const strokes: string[] = [];
  const stroke = ctx.stroke.bind(ctx);
  vi.spyOn(ctx, 'stroke').mockImplementation((path?: Path2D) => {
    if (path) {
      strokes.push(String(ctx.strokeStyle));
      stroke(path);
    } else stroke();
  });
  appearance();
  expect(Array.from(host.querySelectorAll('#swatches button'), (b) => b.getAttribute('aria-label'))).toEqual(swatches);
  expect(Array.from(host.querySelectorAll('#shape-picker path'), (p) => p.getAttribute('d'))).toEqual(Object.values(markerShapes));
  await userEvent.fill(element('#marker-hex'), '#010101');
  click(button('heart'));
  click(save());
  expect(element('.select-row .symbol path').getAttribute('d')).toBe(markerShapes.heart);
  expect(element('.select-row .symbol svg').getAttribute('stroke')).toBe(darkOutline);
  expect(strokes.at(-1)).toBe(darkOutline);
  select();
  expect(element('#detail .detail-scroll').textContent).toContain('9007199254740993');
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

it('keeps the last world readable during agent loss and resyncs it without another schema', async () => {
  select();
  follow();
  flushSync(() => hub.status(false));
  expect(element('.lamp').textContent).toBe('Offline');
  expect(element('.offline-snapshot').textContent).toContain('last snapshot');
  expect(host.querySelector('.follow-badge, .row.selected')).toBeNull();
  expect(button('Star Actor #1042').disabled).toBe(true);
  await poll();
  expect(host.querySelector('.overlay')).toBeNull();
  select();
  expect(element('#detail .detail-scroll').textContent).toContain('9007199254740993');
  expect(element<HTMLButtonElement>('[title^="Toggle Follow"]').disabled).toBe(true);
  expect(button('Copy ID').disabled).toBe(true);
  expect(button('Export').disabled).toBe(true);
  expect(button('Type appearance').disabled).toBe(true);

  click(button('Resync'));
  flushSync(() => hub.snapshot([1042n], { connected: false }));
  expect(hub.sent.filter((msg) => msg.type === 'resync')).toHaveLength(1);
  expect(element('.lamp').textContent).toBe('Offline');
  expect(element('.select-row').title).toBe('Actor #1042');
  expect(button('Star Actor #1042').disabled).toBe(true);

  flushSync(() => { hub.schema(2); hub.snapshot(); });
  await poll();
  expect(element('.lamp').textContent).toBe('Live');
  expect(host.querySelector('.offline-snapshot')).toBeNull();
  expect(host.querySelector('.row.selected')).toBeNull();
  expect(button('Star Actor #1042').disabled).toBe(false);
});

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

it('keeps Follow while typing the tracked ID, including a shorter, valid ID', async () => {
  flushSync(() => hub.snapshot([1n, 1042n, 10421n, 9n]));
  select();
  follow();
  await userEvent.type(search(), '#');
  expect(host.querySelectorAll('.row')).toHaveLength(4);
  await userEvent.keyboard('1');
  expect(host.querySelectorAll('.row')).toHaveLength(3);
  expect(element('#browse-head kbd').offsetWidth).toBeGreaterThan(0);
  expect(element('.follow-badge').textContent).toContain('1042');
  await userEvent.keyboard('042');
  expect(host.querySelectorAll('.row')).toHaveLength(2);
  await userEvent.keyboard('{Enter}');
  expect(host.querySelectorAll('.row')).toHaveLength(1);
  expect(element('.follow-badge').textContent).toContain('1042');
  await userEvent.keyboard('{Backspace}{Backspace}{Backspace}');
  expect(host.querySelectorAll('.row')).toHaveLength(3);
  expect(element('.follow-badge').textContent).toContain('1042');
  await userEvent.keyboard('{Tab}');
  expect(element('.select-row').title).toBe('Actor #1');
  expect(host.querySelectorAll('.row')).toHaveLength(1);
  expect(host.querySelector('.follow-badge')).toBeNull();
  expect(element('#toast').textContent).toContain('filtered out');
  expect(hub.subscriptions).toEqual(['one']);
});

it('clears a pending ID prefix on the first click without briefly excluding the followed entity', async () => {
  flushSync(() => hub.snapshot([1042n, 9n]));
  select();
  follow();
  await userEvent.type(search(), '#10');
  expect(host.querySelectorAll('.row')).toHaveLength(1);
  await userEvent.click(button('Clear filters'));
  expect(search().value).toBe('');
  expect(host.querySelectorAll('.row')).toHaveLength(2);
  expect(element('.follow-badge').textContent).toContain('1042');
});

it.each(['#1{Enter}', '#9'])('stops Follow when %s excludes the tracked ID', async (query) => {
  flushSync(() => hub.snapshot([1n, 1042n, 9n]));
  select();
  follow();
  await userEvent.type(search(), query);
  expect(host.querySelector('.follow-badge, .row.selected')).toBeNull();
  expect(element('#toast').textContent).toContain('filtered out');
});

it('keeps text and type filters across reconnect and resets them on target change', async () => {
  await userEvent.type(search(), 'act');
  click(button('Filter types'));
  click(element('#type-list .choice'));
  click(element('.type-end .primary'));
  star();
  click(button('Starred only'));
  flushSync(() => { hub.status(false); hub.schema(2); hub.snapshot(); });
  expect(search().value).toBe('act');
  expect(button('Filter types').classList.contains('active')).toBe(true);
  expect(button('Starred only').getAttribute('aria-pressed')).toBe('false');
  hub.targets = ['two'];
  await poll();
  flushSync(() => { hub.schema(3); hub.snapshot(); });
  expect(search().value).toBe('');
  expect(button('Filter types').classList.contains('active')).toBe(false);
  expect(hub.subscriptions).toEqual(['one', 'two']);
});

it('leaves the list where the user scrolled during live changes and reveals keyboard selections', async () => {
  flushSync(() => hub.snapshot(Array.from({ length: 1500 }, (_, i) => BigInt(i + 1))));
  const rows = element('#rows');
  rows.focus();
  await userEvent.keyboard('{End}');
  expect(element('.selected .select-row').title).toBe('Actor #1500');
  expect(rows.scrollTop).toBeGreaterThan(60000);
  rows.scrollTop = 4400;
  await vi.waitFor(() => expect(host.querySelector('.selected')).toBeNull());
  flushSync(() => hub.batch([0n], []));
  expect(rows.scrollTop).toBe(4400);
  flushSync(() => hub.batch([], [1n]));
  expect(rows.scrollTop).toBe(4400);
  const height = rows.clientHeight;
  click(button('Protocol log'));
  await vi.waitFor(() => expect(rows.clientHeight).toBeLessThan(height));
  expect(rows.scrollTop).toBe(4400);
  rows.focus();
  await userEvent.keyboard('{ArrowUp}');
  expect(element('.selected .select-row').title).toBe('Actor #1499');
  expect(rows.scrollTop).toBeGreaterThan(60000);
  await userEvent.fill(search(), '#123');
  expect(rows.scrollTop).toBe(0);
  expect(element('.select-row').title).toBe('Actor #123');
});

it('preserves the world center and scale on resize and log toggles, and still fits explicitly', async () => {
  const canvas = element<HTMLCanvasElement>('#surface');
  const painted = () => vi.waitFor(() => {
    expect(canvas.width).toBe(Math.round(canvas.clientWidth * devicePixelRatio));
    expect(canvas.height).toBe(Math.round(canvas.clientHeight * devicePixelRatio));
  });
  const center = async () => {
    await userEvent.pointer({ target: canvas, coords: { x: canvas.clientWidth / 2, y: canvas.clientHeight / 2 } });
    return element('#cursor').textContent;
  };
  await painted();
  click(button('Zoom in'));
  await userEvent.pointer([
    { target: canvas, coords: { x: 100, y: 120 }, keys: '[MouseLeft>]' },
    { target: canvas, coords: { x: 180, y: 120 } },
    { target: canvas, coords: { x: 180, y: 120 }, keys: '[/MouseLeft]' },
  ]);
  const panned = await center();
  expect(panned).toMatch(/X -[1-9]/);
  const originalHeight = canvas.height;
  click(button('Protocol log'));
  await painted();
  expect(canvas.height).toBeLessThan(originalHeight);
  expect(element('#percent').textContent).toBe('125%');
  expect(await center()).toBe(panned);
  click(button('Protocol log'));
  try {
    await page.viewport(1280, 800);
    await painted();
    expect(element('#percent').textContent).toBe('125%');
    expect(await center()).toBe(panned);
    click(button('Fit map'));
    expect(element('#percent').textContent).toBe('100%');
    expect(await center()).toContain('X 0.00');
  } finally {
    await page.viewport(1440, 900);
  }
});

it('fits a new plane during Follow and keeps the tracked entity centered at the new scale', async () => {
  flushSync(() => hub.snapshot([1042n, 9n], { y: new Map([[9n, 500]]) }));
  const canvas = element<HTMLCanvasElement>('#surface');
  await vi.waitFor(() => expect(canvas.width).toBeGreaterThan(300));
  const cursor = async () => {
    await userEvent.pointer({ target: canvas, coords: { x: canvas.clientWidth / 2 + 100, y: canvas.clientHeight / 2 } });
    return element('#cursor').textContent!.split(' · ');
  };
  click(button('Fit map'));
  const [fittedX] = await cursor();
  await page.getByRole('button', { name: 'XZ' }).click();
  click(button('Zoom in'));
  select();
  follow();
  expect(element('#percent').textContent).toBe('125%');
  await page.getByRole('button', { name: 'XY' }).click();
  expect(element('#percent').textContent).toBe('100%');
  expect(element('.follow-badge').textContent).toContain('1042');
  expect(await cursor()).toEqual([fittedX, 'Y 0.00']);
  flushSync(() => hub.batch([], [], [[1042n, 7]]));
  expect(await cursor()).toEqual([fittedX, 'Y 0.00']);
});

it('keeps zoom on a followed move and refits when the user chooses another space', async () => {
  flushSync(() => hub.snapshot([1n, 1042n]));
  await vi.waitFor(() => expect(element<HTMLCanvasElement>('#surface').width).toBeGreaterThan(300));
  click(button('Zoom in'));
  select();
  follow();
  flushSync(() => hub.batch([], [], [[1042n, 7]]));
  const spaces = element<HTMLSelectElement>('[aria-label="Active space"]');
  expect(spaces.value).toBe('7');
  expect(element('#percent').textContent).toBe('125%');
  await userEvent.selectOptions(spaces, '0');
  expect(host.querySelector('.follow-badge')).toBeNull();
  expect(element('#percent').textContent).toBe('100%');
});
