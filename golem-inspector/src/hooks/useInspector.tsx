import { createContext, useCallback, useContext, useLayoutEffect, useEffect, useMemo, useRef, useState, useSyncExternalStore, type ReactNode } from 'react';
import { chooseTargetId, fetchTargets, targetsUrlFromWs, updateTargetSearch, type InspectorTarget } from '../api/targets';
import { createWsClient, DEFAULT_WS_URL } from '../api/wsClient';
import { defaultPlane, defaultMarker, loadProfile, profileKey, type Profile, type Plane } from '../lib/entityTypes';
import { EMPTY_FILTERS, filterEntities, reconcile, spacesOf, startObservation, type ClientFilters } from '../lib/filters';
import { createConnectionStore, type ConnectionState } from '../store/connectionStore';
import { createDebugLog } from '../store/debugLog';
import { createEntityStore, isSnapshotReady, type EntityRecord, type EntityStoreSnapshot } from '../store/entityStore';

type InspectorContextValue = ReturnType<typeof useInspectorModel>;
const InspectorContext = createContext<InspectorContextValue | null>(null);

function replaceSearch(targetId: string | null) {
  const search = updateTargetSearch(window.location.search, targetId);
  window.history.replaceState(null, '', `${window.location.pathname}${search}${window.location.hash}`);
}

function useInspectorModel() {
  const requestedRef = useRef(new URLSearchParams(window.location.search).get('targetId'));
  const entityStore = useMemo(() => {
    const store = createEntityStore();
    if (requestedRef.current) store.setTarget(requestedRef.current);
    return store;
  }, []);
  const connectionStore = useMemo(() => createConnectionStore(DEFAULT_WS_URL), []);
  const debugLog = useMemo(() => createDebugLog(), []);

  const [filters, setFilters] = useState<ClientFilters>(EMPTY_FILTERS);
  const [selectedTargetId, setSelectedTargetId] = useState<string | null>(requestedRef.current);
  const selectedTargetRef = useRef(selectedTargetId);
  selectedTargetRef.current = selectedTargetId;
  const [targets, setTargets] = useState<InspectorTarget[]>([]);
  const [targetsLoading, setTargetsLoading] = useState(true);
  const [targetsError, setTargetsError] = useState<string | null>(null);
  const [planeOverride, setPlaneOverride] = useState<Plane | null>(null);

  const client = useMemo(
    () => createWsClient({ entityStore, connectionStore, debugLog, getTargetId: () => selectedTargetRef.current }),
    [entityStore, connectionStore, debugLog],
  );

  useEffect(() => {
    client.start();
    return () => client.stop();
  }, [client]);

  const selectTarget = useCallback(
    (targetId: string) => {
      if (selectedTargetRef.current === targetId) return;
      selectedTargetRef.current = targetId;
      setSelectedTargetId(targetId);

      setPlaneOverride(null);
      // Type names come from the target's schema and spaces from its
      // entities, so no filter carries over to another target.
      setFilters(EMPTY_FILTERS);
      entityStore.setTarget(targetId);
      replaceSearch(targetId);
      if (client.isOpen()) client.subscribe(targetId);
    },
    [client, entityStore],
  );

  useEffect(() => {
    const controller = new AbortController();
    const url = targetsUrlFromWs(DEFAULT_WS_URL);
    const refresh = async () => {
      try {
        const next = await fetchTargets(url, controller.signal);
        setTargets(next);
        setTargetsError(null);
        const chosen = chooseTargetId(next, requestedRef.current, selectedTargetRef.current);
        requestedRef.current = null;
        if (chosen && chosen !== selectedTargetRef.current) {
          selectTarget(chosen);
        } else if (!chosen && selectedTargetRef.current !== null) {
          // The target went away; keep showing nothing rather than stale data.
          selectedTargetRef.current = null;
          setSelectedTargetId(null);

          setPlaneOverride(null);
          setFilters(EMPTY_FILTERS);
          entityStore.setTarget(null);
          replaceSearch(null);
        }
      } catch (err) {
        if (!controller.signal.aborted) setTargetsError(err instanceof Error ? err.message : 'Target registry failed');
      } finally {
        if (!controller.signal.aborted) setTargetsLoading(false);
      }
    };
    void refresh();
    const timer = window.setInterval(() => void refresh(), 2_000);
    return () => {
      controller.abort();
      window.clearInterval(timer);
    };
  }, [entityStore, selectTarget]);

  const snap = useSyncExternalStore(entityStore.subscribe, entityStore.getState, entityStore.getState);
  const conn = useSyncExternalStore(connectionStore.subscribe, connectionStore.getState, connectionStore.getState);
  const selectedTarget = targets.find((t) => t.targetId === selectedTargetId) ?? null;
  const ready = conn.status === 'connected' && isSnapshotReady(snap) && snap.agentConnected &&
    snap.targetId === selectedTargetId && !!selectedTarget?.connected;
  const canUseSnapshot = () => {
    const current = entityStore.getState();
    return ready && current.session === snap.session && current.schema === snap.schema && isSnapshotReady(current) &&
      current.agentConnected && connectionStore.getState().status === 'connected';
  };
  const [notice, notify] = useState('');
  useEffect(() => {
    if (!notice) return;
    const timeout = setTimeout(() => notify(''), 3500);
    return () => clearTimeout(timeout);
  }, [notice]);

  const spaces = useMemo(() => spacesOf(snap.entities.values()), [snap.entities]);
  const [previous, setObservation] = useState(() => startObservation(snap.session));
  const observation = reconcile(previous, snap, spaces, filters);
  const { space, stars, following, selectedId } = observation;
  // Render the destination and new selection together, even if the old space just vanished.
  useLayoutEffect(() => {
    if (previous === observation) return;
    if (previous.following && !following && previous.session === snap.session) {
      notify(previous.selectedId !== null && snap.entities.has(previous.selectedId)
        ? 'Follow stopped because the entity is filtered out.' : 'Follow stopped because the entity was removed.');
    }
    setObservation(observation);
  }, [previous, observation, following, snap]);

  const view = useMemo(() => filterEntities(snap.entities.values(), space, filters, stars),
    [snap.entities, space, filters, stars]);
  const [centerRequest, setCenterRequest] = useState(0);
  const center = () => setCenterRequest((n) => n + 1);
  const changeSpace = (space: number) => setObservation({ ...observation, space, selectedId: null, following: false });
  const selectEntity = (id: bigint | null) => setObservation({ ...observation, selectedId: id, following: following && id === selectedId });
  const setFollowing = (on: boolean) => setObservation({ ...observation, following: on && selectedId !== null });
  const toggleStar = (id: bigint) => {
    const next = new Set(stars);
    if (!next.delete(id)) next.add(id);
    setObservation({ ...observation, stars: next });
  };

  const key = selectedTarget ? profileKey(selectedTarget) : null;
  const [profiles, setProfiles] = useState(() => new Map<string, Profile>());
  const profile = useMemo<Profile>(() => key ? profiles.get(key) ?? loadProfile(key) : new Map(), [profiles, key]);
  const defaults = useMemo(() => new Map(snap.schema?.entities.map((e, i) => [e.name, defaultMarker(e.name, i)])), [snap.schema]);
  const marker = useCallback((name: string) => profile.get(name) ?? defaults.get(name) ?? defaultMarker(name, -1), [profile, defaults]);
  const saveProfile = (draft: Profile) => {
    if (!key) return;
    setProfiles(new Map(profiles).set(key, draft));
    try {
      localStorage.setItem(key, JSON.stringify(Object.fromEntries(draft)));
      notify('Type appearance saved');
    } catch {
      notify('Browser storage unavailable. Changes last until reload.');
    }
  };

  const searchRef = useRef<HTMLInputElement>(null);
  const typesRef = useRef<HTMLButtonElement>(null);
  return {
    entityStore, connectionStore, debugLog, client, snap, ready, canUseSnapshot, notice, notify,
    filters, setFilters, spaces, changeSpace, ...view, ...observation, selectEntity, toggleStar,
    center, centerRequest, setFollowing, searchRef, typesRef,
    targets, targetsLoading, targetsError, selectedTargetId, selectedTarget, selectTarget,
    plane: planeOverride ?? defaultPlane(snap.schema), setPlane: setPlaneOverride,
    defaults, marker, profile, saveProfile,
  };
}

export function InspectorProvider({ children }: { children: ReactNode }) {
  const value = useInspectorModel();
  return <InspectorContext.Provider value={value}>{children}</InspectorContext.Provider>;
}

export function useInspector(): InspectorContextValue {
  const ctx = useContext(InspectorContext);
  if (!ctx) throw new Error('useInspector must be used within InspectorProvider');
  return ctx;
}

export function useEntityStore(): EntityStoreSnapshot {
  return useInspector().snap;
}

export function useConnectionStore(): ConnectionState {
  const { connectionStore } = useInspector();
  return useSyncExternalStore(connectionStore.subscribe, connectionStore.getState, connectionStore.getState);
}

export function useDebugLog() {
  const { debugLog } = useInspector();
  return useSyncExternalStore(debugLog.subscribe, debugLog.getState, debugLog.getState);
}

export function useSelectedEntity(): EntityRecord | null {
  const { selectedId } = useInspector();
  const snap = useEntityStore();
  return selectedId === null ? null : (snap.entities.get(selectedId) ?? null);
}
