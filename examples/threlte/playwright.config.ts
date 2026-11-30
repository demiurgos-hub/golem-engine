import { defineConfig } from '@playwright/test';

const baseURL = process.env.PLAYWRIGHT_BASE_URL ?? 'http://127.0.0.1:8080';
// A second server for the transport-worker test: WebTransport with a WebSocket fallback.
const webTransportURL = process.env.PLAYWRIGHT_WEBTRANSPORT_BASE_URL ?? 'http://127.0.0.1:8090';

export default defineConfig({
  testDir: './test/browser',
  workers: 1,
  timeout: 30_000,
  use: {
    baseURL,
    browserName: 'chromium',
    channel: process.env.PLAYWRIGHT_CHANNEL,
    viewport: { width: 1400, height: 1000 },
    launchOptions: { args: ['--enable-unsafe-swiftshader'] },
    trace: 'retain-on-failure',
  },
  webServer: process.env.PLAYWRIGHT_BASE_URL ? undefined : [
    {
      command: 'npm run server',
      url: `${baseURL}/api/health`,
      reuseExistingServer: !process.env.CI,
      timeout: 30_000,
    },
    {
      command: 'npm run server -- -addr 127.0.0.1:8090 -transport webtransport -realtime-addr 127.0.0.1:4453',
      url: `${webTransportURL}/api/health`,
      reuseExistingServer: !process.env.CI,
      timeout: 30_000,
    },
  ],
});
