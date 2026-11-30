<script lang="ts">
  import { configureTransportWorker, connectPlanFromRealtimeConfig, fetchRealtimeConfig } from 'golem-engine';
  import { GolemProvider } from 'golem-threlte';
  import { createClient } from './generated/client/client.js';
  import { golemAdapter } from './generated/threlte/GolemThrelte.js';
  import Garden from './Garden.svelte';

  // ?transport=webtransport uses the server's realtime bootstrap (WebTransport
  // first, WebSocket fallback); &worker=off keeps WebTransport on the main thread.
  const params = new URLSearchParams(location.search);
  const realtime = params.get('transport') === 'webtransport';
  if (params.get('worker') === 'off') configureTransportWorker({ enabled: false });

  const source = {
    kind: 'owned' as const,
    config: {
      createClient,
      // Evaluated after provider mount, and again on each reconnect attempt.
      connectionOptions: async () => realtime
        ? connectPlanFromRealtimeConfig(await fetchRealtimeConfig('/api/realtime-config'))
        : {
          transport: 'websocket' as const,
          url: `${location.protocol === 'https:' ? 'wss:' : 'ws:'}//${location.host}/api/ws`,
        },
      maxReconnectAttempts: 0,
      reconnectBaseDelay: 500,
    },
  };
</script>

<GolemProvider adapter={golemAdapter} {source}>
  <Garden />
</GolemProvider>
