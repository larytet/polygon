// Starts the emulated Polygon or a proxy for the browser tests against a throw-away config and cache, and runs until stopped.
//   node start-server.js emulator   Polygon emulator on :19000 (key "e2e-key-1234")
//   node start-server.js edit       proxy 18080, console 18081, editing and restart on; supervised: exit code 3 starts it again
//   node start-server.js readonly   proxy 18090, console 18091, editing off
// It writes .state/<name>.json (config path, cache dir) for the tests and removes everything on exit.
const fs = require('fs');
const os = require('os');
const path = require('path');
const { spawn } = require('child_process');

const name = process.argv[2];
const bin = (n) => path.join(__dirname, 'bin', n);
for (const n of ['polygonproxy', 'emulator']) {
  if (!fs.existsSync(bin(n))) { console.error(`${bin(n)} is missing: run "npm run build" (or "npm test") first`); process.exit(1); }
}
const stateDir = path.join(__dirname, '.state');
fs.mkdirSync(stateDir, { recursive: true });

if (name === 'emulator') {
  const child = spawn(bin('emulator'), [], { stdio: 'inherit', env: { ...process.env, EMU_KEY: 'e2e-key-1234', EMU_ADDR: '127.0.0.1:19000' } });
  for (const sig of ['SIGTERM', 'SIGINT']) process.on(sig, () => { child.kill(); process.exit(0); });
  child.on('exit', (code) => process.exit(code ?? 1));
  return;
}

const settings = {
  edit: { proxy: 18080, admin: 18081, token: 'e2e-admin', edit: true },
  readonly: { proxy: 18090, admin: 18091, token: 's3cret', edit: false },
}[name];
if (!settings) throw new Error('usage: start-server.js emulator|edit|readonly');

const work = fs.mkdtempSync(path.join(os.tmpdir(), `pp-ui-${name}-`));
const cache = path.join(work, 'cache');
const configPath = path.join(work, 'polygonproxy.toml');
// comments and a custom layout on purpose: editing from the console must keep them
fs.writeFileSync(configPath, `# config of the browser tests
[polygon]
api_key = "e2e-key-1234"   # the emulator's key
base_url = "http://127.0.0.1:19000"

[server]
listen = "127.0.0.1:${settings.proxy}"
admin_listen = "127.0.0.1:${settings.admin}"
admin_token = "${settings.token}"

[rate_limit]
calls_per_second = 30   # Polygon's limit is higher; keep headroom
burst = 30

[cache]
dir = "${cache}"
max_bytes = "50MiB"
min_free_disk = "0"

[evict]
interval = "60s"

[ui]
allow_edit = ${settings.edit}
allow_restart = ${settings.edit}
sample_interval = "1s"
`, { mode: 0o600 });
fs.writeFileSync(path.join(stateDir, `${name}.json`), JSON.stringify({ configPath, cache, ...settings }));

let child, stopping = false;
function run() {
  child = spawn(bin('polygonproxy'), ['serve', '--config', configPath], { stdio: 'inherit' });
  child.on('exit', (code) => {
    // the console's "Restart now" exits with code 3, which a systemd unit with Restart=on-failure turns into a restart
    if (!stopping && code === 3) { console.log('supervisor: restarting after exit code 3'); setTimeout(run, 200); return; }
    cleanup(); process.exit(code ?? 0);
  });
}
function cleanup() { fs.rmSync(work, { recursive: true, force: true }); fs.rmSync(path.join(stateDir, `${name}.json`), { force: true }); }
for (const sig of ['SIGTERM', 'SIGINT']) process.on(sig, () => { stopping = true; child.kill('SIGTERM'); setTimeout(() => { cleanup(); process.exit(0); }, 500); });
run();
