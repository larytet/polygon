// Console with editing off.
const { test, expect } = require('@playwright/test');
const { state, open } = require('./common');

const TOKEN = 's3cret';

test('read-only: no editing anywhere', async ({ page, request }) => {
  const s = state('readonly');
  await open(page, TOKEN, '#configuration');
  await expect(page.locator('#editpill')).toHaveText('Read-only');
  await page.getByTestId('f-rate_limit.burst').click();
  await expect(page.getByTestId('in-rate_limit.burst')).toHaveCount(0);
  await expect(page.getByTestId('f-telemetry.enabled')).toBeDisabled();
  await expect(page.getByTestId('raw')).toHaveJSProperty('readOnly', true);
  await expect(page.locator('#savebar')).toBeHidden();
  await expect(page.locator('#restartbtn')).toBeHidden();
  const h = { Authorization: 'Bearer ' + TOKEN, 'X-Requested-With': 'polygonproxy-ui', 'Content-Type': 'application/json' };
  const put = await request.put(`http://127.0.0.1:${s.admin}/ui/api/config`, { headers: h, data: { text: 'x', etag: 'x' } });
  expect(put.status()).toBe(403);
  expect((await put.json()).error).toContain('editing is disabled');
  const restart = await request.post(`http://127.0.0.1:${s.admin}/ui/api/restart`, { headers: h, data: {} });
  expect(restart.status()).toBe(403);
});

test('read-only: the pages still show the data', async ({ page, request }) => {
  const s = state('readonly');
  await request.get(`http://127.0.0.1:${s.proxy}/v2/aggs/ticker/CCC/range/1/day/2024-03-01/2024-03-29`);
  await open(page, TOKEN);
  await expect(page.getByTestId('o-up')).toHaveText('1');
  await page.getByRole('tab', { name: 'Cache' }).click();
  await expect(page.getByTestId('series')).toContainText('aggs|CCC|1|day|true');
  await page.getByRole('tab', { name: 'Performance' }).click();
  await expect(page.locator('#c-req svg')).toBeVisible({ timeout: 20_000 });
});

test('light and dark theme both render', async ({ page }) => {
  for (const scheme of ['light', 'dark']) {
    await page.emulateMedia({ colorScheme: scheme });
    await open(page, TOKEN);
    const bg = await page.evaluate(() => getComputedStyle(document.body).backgroundColor);
    expect(bg).toBe(scheme === 'dark' ? 'rgb(14, 19, 28)' : 'rgb(243, 245, 249)');
    await expect(page.getByTestId('state-pill')).toContainText('Running');
  }
});

test('small screens: no horizontal page scroll', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 800 });
  await open(page, TOKEN, '#cache');
  await expect(page.getByTestId('k-used')).not.toHaveText('–');
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
});
