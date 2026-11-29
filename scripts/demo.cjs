// Record two isolated browser sessions against a fresh demo with HOLD_TTL=15s.
// Requires Playwright and ffmpeg; see README. This script never resets the DB.
const { chromium } = require('playwright');
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const path = require('node:path');
const { execFileSync } = require('node:child_process');

async function main() {
  const origin = process.env.DEMO_URL || 'http://localhost:8080';
  const frames = await fs.mkdtemp(path.join(require('node:os').tmpdir(), 'booking-demo-'));
  const browser = await chromium.launch({
    headless: true,
    ...(process.env.CHROMIUM_PATH ? { executablePath: process.env.CHROMIUM_PATH } : {}),
  });
  let recording = false;
  let capture;
  const errors = [];
  const pause = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
  try {
    const a = await browser.newContext({ viewport: { width: 760, height: 940 } });
    const b = await browser.newContext({ viewport: { width: 760, height: 940 } });
    const first = await a.newPage();
    const second = await b.newPage();
    for (const page of [first, second]) page.on('pageerror', (error) => errors.push(String(error)));
    await Promise.all([first.goto(`${origin}/events/1`), second.goto(`${origin}/events/1`)]);
    const free = (page) => page.getByRole('button', { name: 'A1 — Свободно', exact: true });
    await Promise.all([free(first).waitFor(), free(second).waitFor()]);
    assert.notEqual((await a.cookies())[0].value, (await b.cookies())[0].value);
    recording = true;
    capture = (async () => {
      for (let i = 0; recording; i++) {
        const started = Date.now();
        await Promise.all([first, second].map((p, side) => p.screenshot({
          path: path.join(frames, `${side}-${String(i).padStart(4, '0')}.png`),
        })));
        await pause(Math.max(0, 500 - (Date.now() - started)));
      }
    })();
    await pause(1000);
    // Delay background reads briefly so the second viewer clicks a genuinely
    // stale screen. The server and both POST responses remain unmodified.
    let releaseReads;
    const readGate = new Promise((resolve) => { releaseReads = resolve; });
    let delayReads = true;
    await second.route('**/api/events/1/seats', async (route) => {
      if (delayReads) await readGate;
      await route.continue();
    });
    const createdResponse = first.waitForResponse((r) => r.url().endsWith('/api/holds') && r.request().method() === 'POST');
    await free(first).click();
    const created = await createdResponse;
    assert.equal(created.status(), 201);
    const original = await created.json();
    await first.locator('#hold-panel').waitFor({ state: 'visible' });
    await pause(1200);
    const conflictResponse = second.waitForResponse((r) => r.url().endsWith('/api/holds') && r.status() === 409);
    await free(second).click();
    assert.equal((await (await conflictResponse).json()).error.code, 'seat_unavailable');
    delayReads = false;
    releaseReads();
    await second.getByRole('button', { name: 'A1 — Занято', exact: true }).waitFor();
    assert.equal(await second.locator('#notice-text').innerText(), 'Место уже занято');
    await pause(1500);
    await first.reload();
    await first.locator('#hold-panel').waitFor({ state: 'visible' });
    const restored = await (await a.request.get(`${origin}/api/events/1/seats`)).json();
    assert.equal(restored.seats[0].hold_id, original.hold_id);
    assert.equal(restored.seats[0].expires_at, original.expires_at);
    // A tab in the same browser context must recover that same viewer.
    const sameProfile = await a.newPage();
    await sameProfile.goto(`${origin}/events/1`);
    await sameProfile.getByRole('button', { name: 'A1 — Ваша бронь', exact: true }).waitFor();
    await sameProfile.close();
    await free(first).waitFor({ timeout: 25000 });
    await second.locator('#refresh-button').click();
    await free(second).waitFor();
    await pause(1500);
    await free(second).click();
    await second.locator('#hold-panel').waitFor({ state: 'visible' });
    await pause(1200);
    await second.locator('#confirm-button').click();
    await second.locator('#ticket-panel').waitFor({ state: 'visible' });
    const ticket = await second.locator('#ticket-id').innerText();
    assert.match(ticket, /^[0-9a-f-]{36}$/);
    await first.locator('#refresh-button').click();
    await first.getByRole('button', { name: 'A1 — Занято', exact: true }).waitFor();
    await pause(2000);
    await second.reload();
    await second.locator('#ticket-panel').waitFor({ state: 'visible' });
    assert.equal(await second.locator('#ticket-id').innerText(), ticket);
    await pause(1500);
    recording = false;
    await capture;
    assert.deepEqual(errors, []);
    await fs.mkdir(path.join(__dirname, '..', 'docs'), { recursive: true });
    const output = path.join(__dirname, '..', 'docs', 'demo.gif');
    execFileSync('ffmpeg', ['-y', '-loglevel', 'error', '-framerate', '2', '-i', `${frames}/0-%04d.png`,
      '-framerate', '2', '-i', `${frames}/1-%04d.png`, '-filter_complex',
      '[0:v][1:v]hstack,scale=1280:-1:flags=lanczos,split[x][y];[x]palettegen[p];[y][p]paletteuse=dither=bayer',
      '-loop', '0', output]);
    console.log(JSON.stringify({ result: 'passed', ticket, recording: output }));
  } finally {
    recording = false;
    if (capture) await capture.catch(() => {});
    await browser.close();
    await fs.rm(frames, { recursive: true, force: true });
  }
}
main().catch((error) => { console.error(error); process.exitCode = 1; });
