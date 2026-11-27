// Browser tests of the web console (internal/ui). `npm test` builds the binaries, starts an emulated Polygon and two proxies, runs the specs.
//   edit      editing and restart on, admin token "e2e-admin"
//   readonly  editing off, admin token "s3cret"
// PW_CHROME=/usr/bin/google-chrome uses an installed Chrome; otherwise run `npx playwright install chromium` once.
const { defineConfig } = require('@playwright/test');

const launchOptions = process.env.PW_CHROME ? { executablePath: process.env.PW_CHROME } : {};
const server = (name, url) => ({ command: `node start-server.js ${name}`, url, reuseExistingServer: false, timeout: 60_000, gracefulShutdown: { signal: 'SIGTERM', timeout: 15_000 } });
module.exports = defineConfig({
  testDir: './tests',
  workers: 1,
  fullyParallel: false,
  timeout: 60_000,
  expect: { timeout: 15_000 },
  retries: process.env.CI ? 1 : 0,
  reporter: [['list'], ['html', { open: 'never' }]],
  use: { launchOptions, trace: 'retain-on-failure', screenshot: 'only-on-failure' },
  projects: [
    { name: 'edit', testMatch: /edit\.spec\.js/, use: { baseURL: 'http://127.0.0.1:18081' } },
    { name: 'readonly', testMatch: /readonly\.spec\.js/, use: { baseURL: 'http://127.0.0.1:18091' } },
  ],
  webServer: [
    server('emulator', 'http://127.0.0.1:19000/healthz'),
    server('edit', 'http://127.0.0.1:18081/ui/'),
    server('readonly', 'http://127.0.0.1:18091/ui/'),
  ],
});
