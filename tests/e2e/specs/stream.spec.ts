import { test, expect } from '@playwright/test';
import { BASE_URL, DAD_TOKEN } from '../playwright.config.js';
import { acquire, ensureSessionFree, release } from './helpers.js';

// Runs after desktop.spec.ts (alphabetical order, workers: 1). The desktop
// page is used only as a same-origin page to open raw WebSockets from.
test.describe.serial('browser stream', () => {
  let sid: string | null = null;

  test.beforeAll(async ({ request }) => {
    await ensureSessionFree(request, 30_000);
    sid = (await acquire(request, 'e2e-playwright-stream')).id;
  });

  test.afterAll(async ({ request }) => {
    if (sid) {
      await release(request, sid).catch(() => {});
      sid = null;
    }
  });

  // Split mode (the default): the ?session= check does not apply at all —
  // viewing is passive and control rides the browser limiter, so a bogus
  // session id neither blocks the connection nor refuses control. (Legacy
  // mode's 409-at-connect for an unknown session is covered by the Go tests
  // in cmd/dad/browser_stream_v1_test.go.)
  test('unknown session is ignored: stream opens and control is acked', async ({ page }) => {
    await page.goto(`${BASE_URL}/portal/?token=${DAD_TOKEN}`);
    const ok = await page.evaluate(
      () =>
        new Promise<boolean>((resolve) => {
          const ws = new WebSocket(`ws://${location.host}/v1/browser/stream?session=ses_wrong`);
          const timer = setTimeout(() => resolve(false), 10_000);
          ws.onopen = () => ws.send(JSON.stringify({ type: 'navigate', url: 'about:blank', id: 7 }));
          ws.onmessage = (ev) => {
            if (typeof ev.data !== 'string') return;
            try {
              const m = JSON.parse(ev.data);
              if (m.type === 'ack' && m.id === 7) {
                clearTimeout(timer);
                ws.close();
                resolve(m.ok === true);
              }
            } catch {
              // state frames etc. — keep waiting for the ack
            }
          };
          ws.onerror = () => {
            clearTimeout(timer);
            resolve(false);
          };
        }),
    );
    expect(ok).toBe(true);
  });

  test('live session streams frames', async ({ page }) => {
    await page.goto(`${BASE_URL}/portal/?token=${DAD_TOKEN}`);
    const gotFrame = await page.evaluate(
      (session: string | null) =>
        new Promise<boolean>((resolve) => {
          const ws = new WebSocket(
            `ws://${location.host}/v1/browser/stream?session=${encodeURIComponent(session ?? '')}`,
          );
          ws.binaryType = 'arraybuffer';
          const timer = setTimeout(() => {
            ws.close();
            resolve(false);
          }, 15_000);
          ws.onmessage = (ev) => {
            if (typeof ev.data !== 'string') {
              clearTimeout(timer);
              ws.close();
              resolve(true);
            }
          };
          ws.onerror = () => {
            clearTimeout(timer);
            resolve(false);
          };
        }),
      sid,
    );
    expect(gotFrame).toBe(true);
  });
});
