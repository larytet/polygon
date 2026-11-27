const fs = require('fs');
const path = require('path');

const state = (name) => JSON.parse(fs.readFileSync(path.join(__dirname, '..', '.state', `${name}.json`), 'utf8'));
const KEY = 'e2e-key-1234';

// open the console and unlock it with the admin token
async function open(page, token, hash = '') {
  await page.goto('/ui/' + hash);
  // the page keeps the token in sessionStorage, so a second visit in the same context needs no prompt
  await page.waitForFunction(() => !document.getElementById('lock').hidden || document.getElementById('statetext').textContent !== 'Connecting…');
  if (await page.locator('#lock').isVisible()) {
    await page.getByTestId('token').fill(token);
    await page.getByTestId('token').press('Enter');
  }
  await expect_unlocked(page);
}
async function expect_unlocked(page) {
  await page.locator('#lock').waitFor({ state: 'hidden' });
}
const aggs = (port, ticker, from, to) => `http://127.0.0.1:${port}/v2/aggs/ticker/${ticker}/range/1/day/${from}/${to}`;
const emulatorCalls = async (request) => (await (await request.get('http://127.0.0.1:19000/control/stats')).json()).total;

module.exports = { state, KEY, open, aggs, emulatorCalls };
