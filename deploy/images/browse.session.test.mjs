import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { accessSync, constants, readFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { createRequire } from 'node:module';
import { resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const cli = new URL('./browse.mjs', import.meta.url);
const chromium = process.env.CHROMIUM_PATH || '/usr/bin/chromium';
const viewport = [390, 844];
const marker = 'original-document';
let phase = 'runtime prerequisites';

class MissingRuntime extends Error {}

function deadline(promise, ms, label) {
  let timer;
  const timeout = new Promise((_, reject) => {
    timer = setTimeout(() => reject(new Error(`${label} timed out after ${ms}ms`)), ms);
  });
  return Promise.race([promise, timeout]).finally(() => clearTimeout(timer));
}

function runtimeLoader() {
  const require = createRequire(cli);
  let playwrightPackage;
  try {
    accessSync(chromium, constants.X_OK);
    // createRequire honors agent-web's NODE_PATH; native ESM imports do not.
    playwrightPackage = pathToFileURL(require.resolve('playwright-core/package.json')).href;
  } catch (error) {
    if (['ENOENT', 'ENOTDIR', 'EACCES', 'MODULE_NOT_FOUND'].includes(error.code)) {
      throw new MissingRuntime(error.message);
    }
    throw error;
  }
  return 'data:text/javascript,' + encodeURIComponent(`
    import { registerHooks } from 'node:module';
    registerHooks({ resolve(specifier, context, next) {
      // Resolve from the installed package so Node selects its ESM export.
      return next(specifier, specifier === 'playwright-core'
        ? { ...context, parentURL: ${JSON.stringify(playwrightPackage)} } : context);
    } });
  `);
}

async function browse(loader, url, ...args) {
  const child = spawn(process.execPath, ['--import', loader, fileURLToPath(cli), url, ...args], {
    env: { ...process.env, DEBUG: 'pw:browser', DEBUG_COLORS: '0', CHROMIUM_PATH: resolve(chromium) },
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  // Drain both pipes while retaining bounded output, including the launch PID.
  let stdout = '', stderr = '';
  child.stdout.setEncoding('utf8').on('data', (chunk) => { stdout = (stdout + chunk).slice(0, 65_536); });
  child.stderr.setEncoding('utf8').on('data', (chunk) => { stderr = (stderr + chunk).slice(0, 65_536); });
  const done = once(child, 'close');
  try {
    const [code, signal] = await deadline(done, 25_000, 'browse command (including Chromium startup)');
    return { code, signal, stdout, stderr };
  } finally {
    if (child.pid && child.exitCode === null && child.signalCode === null) {
      // Playwright handles SIGINT by closing Chromium. Fall back to its own
      // process group (reported in the launch log) if graceful close hangs.
      child.kill('SIGINT');
      try {
        await deadline(done, 2_000, 'browse graceful teardown');
      } catch (error) {
        console.error(`[CLI teardown] ${error.message}`);
        const pid = stderr.match(/<launched> pid=([1-9]\d*)/)?.[1];
        if (pid) {
          try { process.kill(-Number(pid), 'SIGKILL'); } catch (killError) {
            if (killError.code !== 'ESRCH') console.error(`[Chromium teardown] ${killError.message}`);
          }
        }
        child.kill('SIGKILL');
        await deadline(done, 2_000, 'browse forced teardown');
      }
    }
  }
}

async function test() {
  const loader = runtimeLoader();
  phase = 'fixture startup';
  const fixture = readFileSync(new URL('./browse.session.fixture.html', import.meta.url));
  let visits = 0;
  const server = createServer((req, res) => {
    if (req.url !== '/') return res.writeHead(404).end();
    visits++;
    res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' });
    res.end(fixture);
  });
  const listening = new AbortController();
  try {
    const ready = once(server, 'listening');
    server.listen({ host: '127.0.0.1', port: 0, signal: listening.signal });
    await deadline(ready, 2_000, phase);
    const url = `http://127.0.0.1:${server.address().port}/`;

    phase = 'browse command';
    // One invocation owns one browser/page. The second click is a readiness
    // barrier: the fixture only reveals that button in the reloaded document.
    const { code, signal, stdout, stderr } = await browse(loader, url,
      '--viewport', viewport.join('x'), '--wait', '0',
      '--eval', `(() => {
        window.sessionMarker = ${JSON.stringify(marker)};
        sessionStorage.setItem('browse-session', window.sessionMarker);
        return snapshot();
      })()`,
      '--tap', '30,30', '--eval', 'snapshot()',
      '--type', 'phone', '--eval', 'snapshot()',
      '--key', 'Backspace', '--eval', 'snapshot()',
      '--click', '#reload', '--click', '#reloaded', '--eval', 'snapshot()',
    );
    if (code !== 0 && !stdout && /error while loading shared libraries:/.test(stderr)) {
      throw new MissingRuntime(stderr.trim());
    }
    assert.equal(code, 0, `browse failed (${code ?? signal}):\n${stdout}\n${stderr}`);
    const report = JSON.parse(stdout);
    assert.equal(report.status, 200);
    assert.deepEqual(report.stepErrors, []);
    assert.equal(report.evals.length, 5);

    const initial = { viewport, touches: 0, key: null, value: '', navigation: 'navigate', memory: marker, stored: marker };
    phase = 'initial phone viewport';
    assert.deepEqual(report.evals[0], initial);
    phase = 'tap';
    assert.deepEqual(report.evals[1], { ...initial, touches: 1 });
    phase = 'type';
    assert.deepEqual(report.evals[2], { ...initial, touches: 1, value: 'phone' });
    phase = 'key press';
    assert.deepEqual(report.evals[3], { ...initial, touches: 1, value: 'phon', key: 'Backspace' });
    phase = 'reload';
    assert.deepEqual(report.evals[4], { ...initial, navigation: 'reload', memory: null });
    assert.equal(visits, 2, 'expected only the initial navigation and reload');
  } finally {
    try {
      if (server.listening) {
        const closed = once(server, 'close');
        server.close();
        server.closeAllConnections();
        await deadline(closed, 2_000, 'fixture teardown');
      }
    } finally {
      listening.abort();
    }
  }
}

try {
  await test();
  console.log('browse phone session passed: 390x844, trusted touch, typing, Backspace, reload and sessionStorage');
} catch (error) {
  console.error(`[${phase}]`, error);
  process.exitCode = error instanceof MissingRuntime ? 75 : 1;
}
