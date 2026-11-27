// Console with editing on. Order matters: the last test restarts the process.
const fs = require('fs');
const { test, expect } = require('@playwright/test');
const { state, KEY, open, aggs, emulatorCalls } = require('./common');

const TOKEN = 'e2e-admin';
test.describe.configure({ mode: 'serial' });

test('wrong token is refused, the right one opens the console', async ({ page }) => {
  await page.goto('/ui/');
  await page.getByTestId('token').fill('nope');
  await page.getByTestId('token').press('Enter');
  await expect(page.locator('#lockerr')).toHaveText('Missing or wrong token');
  await page.getByTestId('token').fill(TOKEN);
  await page.getByTestId('token').press('Enter');
  await expect(page.getByTestId('state-pill')).toContainText('Running');
  await expect(page.locator('#editpill')).toHaveText('Editing enabled');
});

test('overview counts match what the proxy and the emulator saw', async ({ page, request }) => {
  const s = state('edit');
  const before = await emulatorCalls(request);
  const url = aggs(s.proxy, 'AAA', '2024-01-02', '2024-01-31');
  expect((await request.get(url)).headers()['x-cache']).toBe('MISS');
  for (let i = 0; i < 3; i++) expect((await request.get(url)).headers()['x-cache']).toBe('HIT');
  expect((await request.get(`http://127.0.0.1:${s.proxy}/v2/aggs/ticker/BAD%2FX/range/1/day/2024-01-02/2024-01-03`)).status()).toBe(400);
  const calls = (await emulatorCalls(request)) - before;
  expect(calls).toBe(1);

  await open(page, TOKEN);
  await expect(page.getByTestId('o-req')).toHaveText('5');
  await expect(page.getByTestId('o-ratio')).toHaveText('75%');
  await expect(page.getByTestId('o-up')).toHaveText('1');
  await expect(page.getByTestId('o-err')).toHaveText('1');
  await expect(page.getByTestId('results')).toContainText('HIT');
  await expect(page.getByTestId('errors')).toContainText('client_error');
  expect(await emulatorCalls(request)).toBe(before + 1); // the console itself makes no Polygon calls
});

test('performance tab draws the charts from live samples', async ({ page, request }) => {
  const s = state('edit');
  await open(page, TOKEN, '#performance');
  for (let i = 0; i < 4; i++) { await request.get(aggs(s.proxy, 'AAA', '2024-01-02', '2024-01-31')); await page.waitForTimeout(1100); }
  for (const id of ['c-req', 'c-lat', 'c-hit', 'c-up', 'c-upms', 'c-err']) {
    await expect(page.locator(`#${id} svg`)).toBeVisible();
    await expect(page.locator(`#${id} path.ln`).first()).toHaveAttribute('d', /^M/);
  }
  await expect(page.locator('#c-up svg .refl')).toHaveCount(1); // the 30 calls/s limit
  await expect(page.locator('#c-hit [data-testid=now]')).toContainText('%');
  // range buttons change the window without breaking the charts
  await page.getByRole('button', { name: '5 min', exact: true }).click();
  await expect(page.getByRole('button', { name: '5 min', exact: true })).toHaveAttribute('aria-pressed', 'true');
  await expect(page.locator('#c-req svg')).toBeVisible();
  await expect(page.locator('#perfnote')).toContainText('sampled every 1 s');
});

test('cache tab shows usage that matches the admin stats', async ({ page, request }) => {
  const s = state('edit');
  await request.get(aggs(s.proxy, 'BBB', '2024-02-01', '2024-02-29'));
  const stats = await (await request.get(`http://127.0.0.1:${s.admin}/admin/stats`, { headers: { Authorization: 'Bearer ' + TOKEN } })).json();
  await open(page, TOKEN, '#cache');
  await expect(page.getByTestId('k-seg')).toHaveText(String(stats.segments));
  await expect(page.getByTestId('k-used')).not.toHaveText('–');
  await expect(page.getByTestId('k-bar')).toBeVisible();
  const series = page.getByTestId('series');
  await expect(series).toContainText('aggs|AAA|1|day|true');
  await expect(series).toContainText('aggs|BBB|1|day|true');
  await expect(page.getByTestId('timespans')).toContainText('day');
  await expect(page.locator('#c-cachebytes svg')).toBeVisible();
  await expect(page.locator('#c-cachebytes svg .refl')).toHaveCount(2); // soft and low watermark
});

test('secrets are masked in the page and in the API', async ({ page, request }) => {
  const s = state('edit');
  const body = await (await request.get(`http://127.0.0.1:${s.admin}/ui/api/config`, { headers: { Authorization: 'Bearer ' + TOKEN } })).json();
  expect(JSON.stringify(body)).not.toContain(KEY);
  expect(JSON.stringify(body)).not.toContain(TOKEN);
  expect(body.text).toContain('api_key = "***"');
  await open(page, TOKEN, '#raw');
  await expect(page.getByTestId('raw')).toHaveValue(/api_key = "\*\*\*"/);
  expect(await page.content()).not.toContain(KEY);
});

test('edit a field in place, review the diff, save, comments and secrets survive', async ({ page }) => {
  const s = state('edit');
  await open(page, TOKEN, '#configuration');
  await expect(page.getByTestId('savemsg')).toBeHidden();
  await page.getByTestId('f-rate_limit.calls_per_second').click();
  const input = page.getByTestId('in-rate_limit.calls_per_second');
  await input.fill('20');
  await input.press('Enter');
  await expect(page.getByTestId('f-rate_limit.calls_per_second')).toHaveText(/20/);
  await expect(page.getByTestId('savemsg')).toContainText('rate_limit.calls_per_second');
  // nothing is written until Save
  expect(fs.readFileSync(s.configPath, 'utf8')).toContain('calls_per_second = 30');
  await page.getByRole('button', { name: 'Review changes' }).click();
  await expect(page.getByTestId('diff')).toContainText('- calls_per_second = 30');
  await expect(page.getByTestId('diff')).toContainText('+ calls_per_second = 20');
  await page.getByTestId('save').click();
  await expect(page.getByTestId('savemsg')).toBeHidden();
  const disk = fs.readFileSync(s.configPath, 'utf8');
  expect(disk).toContain('calls_per_second = 20   # Polygon\'s limit is higher; keep headroom');
  expect(disk).toContain(`api_key = "${KEY}"   # the emulator's key`);
  expect((fs.statSync(s.configPath).mode & 0o777).toString(8)).toBe('600');
  await expect(page.getByTestId('restart-banner')).toBeVisible();
  // the running process still uses the old value until a restart
  const cfg = await (await page.request.get(`http://127.0.0.1:${s.admin}/admin/config`, { headers: { Authorization: 'Bearer ' + TOKEN } })).json();
  expect(cfg.RateLimit.CallsPerSecond).toBe(30);
});

test('toggle and a new key are written into the right section', async ({ page }) => {
  const s = state('edit');
  await open(page, TOKEN, '#configuration');
  await page.getByTestId('f-telemetry.enabled').click();
  await expect(page.getByTestId('savemsg')).toContainText('telemetry.enabled');
  await page.getByTestId('f-evict.files_per_minute').click();
  await page.getByTestId('in-evict.files_per_minute').fill('60');
  await page.getByTestId('in-evict.files_per_minute').press('Enter');
  await page.getByTestId('save').click();
  await expect(page.getByTestId('savemsg')).toBeHidden();
  const disk = fs.readFileSync(s.configPath, 'utf8');
  expect(disk).toMatch(/\[telemetry\]\nenabled = true/);
  expect(disk).toMatch(/\[evict\]\ninterval = "60s"\nfiles_per_minute = 60/);
  // put telemetry back so the restart below does not try to export
  await page.getByTestId('f-telemetry.enabled').click();
  await page.getByTestId('save').click();
  await expect(page.getByTestId('savemsg')).toBeHidden();
  expect(fs.readFileSync(s.configPath, 'utf8')).toMatch(/\[telemetry\]\nenabled = false/);
});

test('the raw editor and the form show the same text', async ({ page }) => {
  await open(page, TOKEN, '#raw');
  const raw = page.getByTestId('raw');
  await raw.fill((await raw.inputValue()).replace('burst = 30', 'burst = 12'));
  await expect(page.getByTestId('savemsg')).toContainText('rate_limit.burst');
  await page.getByRole('tab', { name: 'Configuration' }).click();
  await expect(page.getByTestId('f-rate_limit.burst')).toHaveText(/12/);
  await page.getByRole('button', { name: 'Discard' }).click();
  await expect(page.getByTestId('f-rate_limit.burst')).toHaveText(/30/);
});

test('the server validates: a bad value is refused and nothing is written', async ({ page }) => {
  const s = state('edit');
  const before = fs.readFileSync(s.configPath, 'utf8');
  await open(page, TOKEN, '#raw');
  const raw = page.getByTestId('raw');
  await raw.fill((await raw.inputValue()).replace('burst = 30', 'burst = 0'));
  await page.getByTestId('save').click();
  await expect(page.getByTestId('savemsg')).toContainText('rate_limit values must be positive');
  expect(fs.readFileSync(s.configPath, 'utf8')).toBe(before);
  // the inline editor refuses it too, before it reaches the form
  await page.getByRole('button', { name: 'Discard' }).click();
  await page.getByRole('tab', { name: 'Configuration' }).click();
  await page.getByTestId('f-rate_limit.burst').click();
  await page.getByTestId('in-rate_limit.burst').fill('0');
  await page.getByTestId('in-rate_limit.burst').press('Enter');
  await expect(page.locator('.edit .err')).toContainText('rate_limit values must be positive');
  await page.getByTestId('in-rate_limit.burst').press('Escape');
  await expect(page.getByTestId('f-rate_limit.burst')).toHaveText(/30/);
});

test('a save is refused when the file changed on disk after the page loaded it', async ({ page }) => {
  const s = state('edit');
  await open(page, TOKEN, '#configuration');
  await page.getByTestId('f-cache.finalize_delay').click();
  await page.getByTestId('in-cache.finalize_delay').fill('12h');
  await page.getByTestId('in-cache.finalize_delay').press('Enter');
  fs.appendFileSync(s.configPath, '\n# edited elsewhere\n');
  await page.getByTestId('save').click();
  await expect(page.getByTestId('savemsg')).toContainText('changed on disk');
  expect(fs.readFileSync(s.configPath, 'utf8')).not.toContain('finalize_delay = "12h"');
  await page.getByRole('button', { name: 'Discard' }).click();
});

test('API refuses writes without the CSRF header or from another origin', async ({ request }) => {
  const s = state('edit');
  const base = `http://127.0.0.1:${s.admin}/ui/api`;
  const auth = { Authorization: 'Bearer ' + TOKEN, 'Content-Type': 'application/json' };
  expect((await request.post(`${base}/config/validate`, { headers: auth, data: { text: '' } })).status()).toBe(403);
  const cross = { ...auth, 'X-Requested-With': 'polygonproxy-ui', Origin: 'http://evil.example' };
  expect((await request.put(`${base}/config`, { headers: cross, data: { text: '', etag: 'x' } })).status()).toBe(403);
  expect((await request.get(`${base}/status`)).status()).toBe(401);
});

test('Restart now applies the saved config', async ({ page }) => {
  const s = state('edit');
  await open(page, TOKEN, '#configuration');
  await expect(page.getByTestId('restart-banner')).toBeVisible(); // the first save of this run is still pending
  await page.getByRole('button', { name: 'Restart now' }).click();
  await expect(page.getByTestId('state-pill')).toContainText('Restarting');
  // the supervisor starts the process again; the console reconnects and the banner goes away
  await expect(page.getByTestId('state-pill')).toContainText('Running', { timeout: 30_000 });
  await expect(page.getByTestId('restart-banner')).toBeHidden();
  const cfg = await (await page.request.get(`http://127.0.0.1:${s.admin}/admin/config`, { headers: { Authorization: 'Bearer ' + TOKEN } })).json();
  expect(cfg.RateLimit.CallsPerSecond).toBe(20);
  expect(cfg.Evict.FilesPerMinute).toBe(60);
  // the cache survived the restart
  await expect(page.getByTestId('o-cache')).not.toHaveText('–');
  await page.getByRole('tab', { name: 'Cache' }).click();
  await expect(page.getByTestId('series')).toContainText('aggs|AAA|1|day|true');
});
