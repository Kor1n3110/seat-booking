// Browser transport regressions against a FRESH dedicated demo database.
// Start the app with HOLD_TTL=20s, then run (Playwright/Chromium required):
// DEMO_URL=http://localhost:8080 node scripts/browser-regression.cjs
// No database cleanup is performed; this test consumes the demo's final seat.
const { chromium } = require('playwright');
const assert = require('node:assert/strict');

const pause = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

async function main() {
  const origin = process.env.DEMO_URL || 'http://localhost:8080';
  const browser = await chromium.launch({
    headless: true,
    ...(process.env.CHROMIUM_PATH ? { executablePath: process.env.CHROMIUM_PATH } : {}),
  });
  const errors = [];
  try {
    const context = await browser.newContext();
    const pages = await Promise.all([context.newPage(), context.newPage()]);
    pages.forEach((page) => page.on('pageerror', (error) => errors.push(String(error))));

    // Reproduce the initial cookie race: hold the first session response while
    // both new tabs initialize. Only one request may be sent without a cookie.
    const initialCookies = [];
    await context.route('**/api/demo/session', async (route) => {
      initialCookies.push(await route.request().headerValue('cookie') || '');
      if (initialCookies.length === 1) await pause(400);
      const response = await route.fetch();
      await route.fulfill({ response });
    });
    await Promise.all(pages.map((page) => page.goto(`${origin}/events/1`)));
    const free = (page) => page.getByRole('button', { name: 'A1 — Свободно', exact: true });
    await Promise.all(pages.map((page) => free(page).waitFor()));
    assert.equal(initialCookies.length, 2);
    assert.equal(initialCookies[0], '');
    assert.match(initialCookies[1], /demo_session=[0-9a-f-]{36}/);
    assert.equal(await pages[0].evaluate(() => Boolean(navigator.locks)), true);

    const page = pages[0];
    const requests = [];
    let lostHold;
    let timedOutHold;
    let mode = 'lost';
    await page.route('**/api/holds', async (route) => {
      requests.push(route.request().headers()['idempotency-key']);
      const response = await route.fetch();
      const data = await response.json();
      if (mode === 'lost') {
        lostHold = data;
        mode = 'normal';
        assert.equal(response.status(), 201);
        await route.abort('connectionfailed');
      } else if (mode === 'timeout') {
        timedOutHold = data;
        mode = 'normal';
        assert.equal(response.status(), 201);
        // Exceeds the actual client's 12-second AbortController deadline.
        // The real server already committed; do not simulate a failure code.
        await pause(13000);
        await route.abort('timedout').catch(() => {});
      } else await route.fulfill({ response });
    });

    // Lost response: the snapshot recovers ownership, but the saved operation
    // still needs a retry. Its retry control must remain after timer expiry.
    await free(page).click();
    await page.locator('#retry-button').waitFor({ state: 'visible' });
    await page.locator('#hold-panel').waitFor({ state: 'visible' });
    await pages[1].locator('#refresh-button').click();
    await pages[1].getByRole('button', { name: 'A1 — Ваша бронь', exact: true }).waitFor();
    const secondSnapshot = await (await context.request.get(`${origin}/api/events/1/seats`)).json();
    assert.equal(secondSnapshot.seats[0].hold_id, lostHold.hold_id);
    await free(page).waitFor({ timeout: 25000 });
    assert.equal(await page.locator('#retry-button').isVisible(), true);
    const replayExpired = page.waitForResponse((r) => r.url().endsWith('/api/holds') && r.status() === 200);
    await page.locator('#retry-button').click();
    const expired = await (await replayExpired).json();
    assert.equal(expired.hold_id, lostHold.hold_id);
    assert.equal(expired.expires_at, lostHold.expires_at);
    assert.equal(expired.status, 'expired');
    assert.equal(requests[1], requests[0]);
    await page.waitForFunction(() => !document.querySelector('[aria-label="A1 — Свободно"]').disabled);

    // A new choice gets a new key. The native timeout (DOMException.code=20)
    // must keep that key, and retry must recover exactly the committed hold.
    mode = 'timeout';
    await free(page).click();
    await page.locator('#retry-button').waitFor({ state: 'visible', timeout: 18000 });
    assert.notEqual(requests[2], requests[0]);
    const storedIntent = await page.evaluate(() => JSON.parse(sessionStorage.getItem('seat-booking:pending:1')));
    assert.equal(storedIntent.key, requests[2]);
    const replayTimeout = page.waitForResponse((r) => r.url().endsWith('/api/holds') && r.status() === 200);
    await page.locator('#retry-button').click();
    const recovered = await (await replayTimeout).json();
    assert.equal(recovered.hold_id, timedOutHold.hold_id);
    assert.equal(recovered.expires_at, timedOutHold.expires_at);
    assert.equal(requests[3], requests[2]);
    await page.locator('#confirm-button').waitFor({ state: 'visible' });
    await page.waitForFunction(() => !document.getElementById('confirm-button').disabled);

    // Confirmation commits before expiry, while the response times out after
    // expiry. The next snapshot must restore the ticket and remove stale retry.
    let issued;
    await page.route('**/api/holds/*/confirm', async (route) => {
      const response = await route.fetch();
      assert.equal(response.status(), 200);
      issued = await response.json();
      await pause(13000);
      await route.abort('timedout').catch(() => {});
    });
    await page.locator('#confirm-button').click();
    await page.locator('#ticket-panel').waitFor({ state: 'visible', timeout: 18000 });
    assert.equal(await page.locator('#ticket-id').innerText(), issued.ticket_id);
    assert.equal(await page.locator('#retry-button').isVisible(), false);
    assert.ok(Date.now() >= Date.parse(recovered.expires_at));
    const repeatedTicket = await context.request.post(`${origin}/api/holds/${recovered.hold_id}/confirm`);
    assert.equal(repeatedTicket.status(), 200);
    assert.deepEqual(await repeatedTicket.json(), issued);
    await page.reload();
    await page.locator('#ticket-panel').waitFor({ state: 'visible' });
    assert.equal(await page.locator('#ticket-id').innerText(), issued.ticket_id);
    assert.deepEqual(errors, []);
    console.log(JSON.stringify({ result: 'passed', checks: [
      'simultaneous first tabs share one viewer',
      'lost create reply retains retry through expiry',
      'expired retry uses original key and hold',
      'native fetch timeout preserves create key',
      'confirmation timeout restores ticket and clears retry',
      'confirmed repeat after deadline keeps ticket',
      'reload restores ticket',
    ] }));
  } finally {
    await browser.close();
  }
}

main().catch((error) => { console.error(error); process.exitCode = 1; });
