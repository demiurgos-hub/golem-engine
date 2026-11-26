import { expect, test, type Page } from '@playwright/test';

const webTransportURL = process.env.PLAYWRIGHT_WEBTRANSPORT_BASE_URL ?? 'http://127.0.0.1:8090';
// The server drops a session whose eventual-state datagrams go 3 s unacknowledged.
const freezeMs = 4500;

async function freezeMainThread(page: Page, ms: number): Promise<void> {
  await page.evaluate((duration) => {
    const end = performance.now() + duration;
    while (performance.now() < end) { /* a long render frame on a slow phone */ }
  }, ms);
}

async function connectOverWebTransport(page: Page, query: string): Promise<string> {
  await page.goto(`${webTransportURL}/?transport=webtransport${query}`);
  await expect(page.getByTestId('connection-status')).toHaveText('connected');
  await expect(page.getByTestId('transport')).toContainText('WT');
  await expect(page.getByTestId('session-id')).not.toHaveText('#—');
  return page.getByTestId('session-id').innerText();
}

test('a WebTransport session survives a main-thread freeze longer than the server ACK timeout', async ({ page }) => {
  const errors: string[] = [];
  const warnings: string[] = [];
  const workers: string[] = [];
  page.on('pageerror', (error) => errors.push(error.message));
  page.on('console', (message) => {
    if (message.type() === 'error') errors.push(message.text());
    if (message.type() === 'warning') warnings.push(message.text());
  });
  page.on('worker', (worker) => workers.push(worker.url()));

  const session = await connectOverWebTransport(page, '');
  expect(workers.some((url) => url.includes('transport_worker'))).toBe(true);
  const beforePulse = Number(await page.getByTestId('pulse-count').innerText());

  await freezeMainThread(page, freezeMs);
  await page.waitForTimeout(1500);
  await expect(page.getByTestId('connection-status')).toHaveText('connected');
  await expect(page.getByTestId('session-id')).toHaveText(session);
  await page.getByRole('button', { name: 'Send pulse' }).click();
  await expect(page.getByTestId('pulse-count')).toHaveText(String(beforePulse + 1));

  expect(warnings.filter((warning) => warning.includes('webtransport worker unavailable'))).toEqual([]);
  expect(errors).toEqual([]);
});

test('control: with the transport worker off, the same freeze loses the session', async ({ page }) => {
  const workers: string[] = [];
  page.on('worker', (worker) => workers.push(worker.url()));
  await connectOverWebTransport(page, '&worker=off');
  expect(workers.some((url) => url.includes('transport_worker'))).toBe(false);

  await freezeMainThread(page, freezeMs);
  await expect.poll(
    async () => page.getByTestId('connection-status').innerText(),
    { timeout: 15_000 },
  ).not.toBe('connected');
});
