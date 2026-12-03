// Run with Node 22.15+, playwright-core (local or on NODE_PATH), and Chromium
// (CHROMIUM_PATH, the Playwright install in web, or /usr/bin/chromium).
// No installed browse command is used.
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { once } from 'node:events';
import { access, mkdir, mkdtemp, readFile, rm } from 'node:fs/promises';
import { createServer } from 'node:http';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';

const cli = fileURLToPath(new URL('./browse.mjs', import.meta.url));
const run = promisify(execFile);
const nodePath = [join(import.meta.dirname, '../../web/node_modules'), process.env.NODE_PATH].filter(Boolean).join(delimiter);
const require = createRequire(new URL('../../web/package.json', import.meta.url));
const bundled = require('playwright-core').chromium.executablePath();
const chromiumPath = process.env.CHROMIUM_PATH || process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ||
  await access(bundled).then(() => bundled, () => '/usr/bin/chromium');
const fixture = await readFile(new URL('./browse-self-test.html', import.meta.url));
const server = createServer((req, res) => {
  if (req.url !== '/') {
    res.writeHead(404).end();
    return;
  }
  res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' });
  res.end(fixture);
});

const scratch = await mkdtemp(join(tmpdir(), 'browse-self-test-'));
const home = join(scratch, 'home');
const steps = new Set();
let url;
async function browse(step, ...args) {
  // Only the session directory changes between simulated steps.
  const { stdout } = await run(process.execPath, [cli, ...(args[0] === '--close' ? args : [url, '--wait', '0', ...args])], {
    env: { ...process.env, NODE_PATH: nodePath, CHROMIUM_PATH: step === 'bad-browser' ? join(scratch, 'missing-chromium') : chromiumPath,
      HOME: home, TMPDIR: scratch, BROWSE_SESSION_DIR: step ? join(scratch, step) : '', BROWSE_OWNER_PID: String(process.pid) },
    timeout: 15000,
  });
  return stdout;
}

async function inspect(step, ...actions) {
  if (step) steps.add(step);
  const report = JSON.parse(await browse(step, ...actions, '--eval', 'window.testState()'));
  assert.equal(report.status, 200, 'HTTP status is available even without navigation');
  assert.equal(report.title, 'browse self-test', 'loaded the local fixture');
  assert.deepEqual(report.stepErrors, [], 'CLI reported no action errors');
  assert.equal(report.evals.length, 1, 'CLI returned a fixture snapshot');
  return report.evals[0];
}

let failure;
try {
  await mkdir(home);
  const listening = once(server, 'listening', { signal: AbortSignal.timeout(5000) });
  server.listen(0, '127.0.0.1');
  await listening;
  url = `http://127.0.0.1:${server.address().port}/`;

  const first = await inspect('step-a', '--viewport', '393x852', '--tap', '80,100',
    '--click', '#entry', '--type', 'alphax', '--key', 'Backspace', '--key', 'Enter');
  assert.deepEqual(first.viewport, [393, 852], 'phone viewport');
  assert.equal(first.touch, true, 'touch emulation');
  assert.ok(first.sentinel, 'a trusted touch event set the session sentinel');
  assert.equal(first.focused, true, 'the input is focused before the second CLI call');
  assert.equal(first.input, 'alpha', 'initial typing and Backspace worked');
  assert.equal(first.submitted, 'alpha', 'initial Enter reached the fixture');

  const second = await inspect('step-a', '--type', 'beta', '--key', 'Backspace', '--key', 'Enter');
  assert.equal(second.input, 'alphabet', 'second CLI call must type and press keys in the already focused input');
  assert.equal(second.submitted, 'alphabet', 'Enter reached the fixture after Backspace');
  assert.equal(second.sentinel, first.sentinel, 'second CLI call kept the session sentinel');
  assert.deepEqual(second.viewport, first.viewport, 'second CLI call kept the phone viewport');
  assert.equal(second.touch, true, 'second CLI call kept touch emulation');

  const isolated = await inspect('step-b');
  assert.equal(isolated.sentinel, null, 'a different step must not inherit the session sentinel');
  assert.equal(isolated.input, '', 'a different step must start with a fresh page');

  const reloaded = await inspect('step-a', '--reload');
  assert.equal(reloaded.navigation, 'reload', 'reload performed a browser reload');
  assert.equal(reloaded.sentinel, first.sentinel, 'reload preserved the original session sentinel');

  await browse('step-a', '--close');
  await browse('step-a', '--close');
  assert.equal((await inspect('step-a')).sentinel, null, 'close resets the session');
  assert.ok((await inspect(null, '--tap', '80,100')).sentinel, 'one-shot calls still handle taps');
  assert.equal((await inspect(null)).sentinel, null, 'unscoped calls remain one-shot');

  steps.add('bad-browser');
  await assert.rejects(browse('bad-browser'), { code: 1, stderr: /missing-chromium/ });
} catch (error) {
  failure = error;
} finally {
  try {
    // Close browser sessions before deleting their scratch directories.
    const closed = await Promise.allSettled([...steps].map((step) => browse(step, '--close')));
    for (const result of closed) {
      if (result.status === 'rejected' && !failure) failure = result.reason;
    }
    if (server.listening) {
      const stopped = once(server, 'close');
      server.close();
      server.closeAllConnections();
      await stopped;
    }
  } finally {
    await rm(scratch, { recursive: true, force: true });
  }
}
if (failure) throw failure;
console.log('browse self-test passed');
