import { afterEach, describe, expect, it, vi } from 'vitest';
import { darkMarker, defaultMarker, entityLabel, loadProfile, profileKey } from './entityTypes';

describe('type appearance', () => {
  afterEach(() => vi.unstubAllGlobals());

  it('labels signed IDs exactly and outlines only dark colors', () => {
    expect(entityLabel({ typeName: 'Actor', id: -9007199254740993n })).toBe('Actor #-9007199254740993');
    expect(darkMarker('#010101')).toBe(true);
    expect(darkMarker('#ffffff')).toBe(false);
  });

  it('shares project keys without colliding with unlabeled targets', () => {
    const project = profileKey({ targetId: 'dev', labels: { project: 'demo' } });
    expect(profileKey({ targetId: 'prod', labels: { project: 'demo' } })).toBe(project);
    expect(profileKey({ targetId: 'dev', labels: { project: 'other' } })).not.toBe(project);
    expect(profileKey({ targetId: 'demo', labels: {} })).not.toBe(project);
    expect(profileKey({ targetId: 'dev', labels: {} })).not.toBe(profileKey({ targetId: 'prod', labels: {} }));
  });

  it('rejects invalid colors and symbols and keeps exact names', () => {
    vi.stubGlobal('localStorage', { getItem: () => JSON.stringify({
      Actor: { color: '#ffffff', shape: 'shield' }, actor: { color: 'bad', shape: 'star' },
      Crate: { color: '#567890', shape: 'toString' },
    }) });
    expect([...loadProfile('test')]).toEqual([['Actor', { color: '#ffffff', shape: 'shield' }]]);
    expect(defaultMarker('Actor', 1)).toEqual(defaultMarker('Actor', 1));
  });

  it('falls back to defaults for corrupt or unavailable storage', () => {
    vi.stubGlobal('localStorage', { getItem: () => '{' });
    expect(loadProfile('test').size).toBe(0);
    vi.stubGlobal('localStorage', { getItem: () => { throw new Error('unavailable'); } });
    expect(loadProfile('test').size).toBe(0);
  });
});
