// browse: drive headless Chromium from the shell for QA.
//
//   browse <url> [--viewport 390x844] [--wait 1500] [--shot out.png]
//          [--tap x,y]... [--click <selector>]... [--key <key>]... [--type <text>]...
//          [--eval <js>] [--steps steps.json] [--reload]
//   browse --close
//
// In agent-web steps (or with BROWSE_SESSION_DIR set), repeated calls with
// the same URL keep the current page, including focus and viewport. A new
// URL navigates that page; --reload reloads it. An explicit viewport resizes
// it; mobile emulation is set on first launch. Without a session, calls are one-shot.
//
// Loads the page, runs the actions in order (each followed by --wait ms),
// and prints one JSON report: title, final URL, console errors and warnings,
// page errors, failed requests, steps that failed, the --eval results and the
// screenshot paths. Exits 1 when the page threw, logged console errors or a
// step failed.
//
// --steps takes a JSON array of actions for longer scripts:
//   [{"tap":[195,600]}, {"wait":500}, {"key":"Space"}, {"type":"crane"}, {"click":"#restart"},
//    {"eval":"window.game?.score"}, {"shot":"after.png"}]
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { accessSync, constants, mkdirSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { createServer, request } from 'node:http';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';

const sessionDir = process.env.BROWSE_SESSION_DIR;
const socketPath = sessionDir && resolve(sessionDir, 'browse.sock');
const startupMs = 10000;
const teardownMs = 5000;
const delay = (ms) => new Promise((done) => setTimeout(done, ms));

function parseArgs(args) {
  if (!args.length || args[0] === '-h' || args[0] === '--help') {
    console.log(readFileSync(new URL(import.meta.url)).toString().split('\n').filter((l) => l.startsWith('//')).map((l) => l.slice(3)).join('\n'));
    process.exit(args.length ? 0 : 2);
  }
  if (args[0] === '--close' && args.length === 1) return { close: true };
  const url = args.shift();
  let close = false;
  let viewport;
  let reload = false;
  let wait = 1000;
  const steps = [];
  let finalShot = null;
  for (let i = 0; i < args.length; i++) {
    const a = args[i], v = args[i + 1];
    switch (a) {
      case '--viewport': { const [w, h] = v.split('x').map(Number); viewport = { width: w, height: h }; i++; break; }
      case '--wait': wait = Number(v); i++; break;
      case '--reload': reload = true; break;
      case '--close': close = true; break;
      case '--shot': finalShot = v; i++; break;
      case '--tap': steps.push({ tap: v.split(',').map(Number) }); i++; break;
      case '--click': steps.push({ click: v }); i++; break;
      case '--key': steps.push({ key: v }); i++; break;
      case '--type': steps.push({ type: v }); i++; break;
      case '--eval': steps.push({ eval: v }); i++; break;
      case '--steps': steps.push(...JSON.parse(readFileSync(v, 'utf8'))); i++; break;
      default: console.error(`unknown argument ${a}`); process.exit(2);
    }
  }

  return { close, url, viewport, reload, wait, steps, finalShot, cwd: process.cwd() };
}

let browser, page, opening, requestedUrl, status, fallbackHome;
let report;

async function open(viewport = { width: 390, height: 844 }) {
  // agent-web installs Playwright globally, via NODE_PATH.
  const { chromium } = createRequire(import.meta.url)('playwright-core');
  // Chromium refuses to start if it cannot write its crash database under HOME.
  let home = process.env.HOME || '';
  try { accessSync(home, constants.W_OK); } catch { home = fallbackHome = mkdtempSync(join(tmpdir(), 'browse-home-')); }
  browser = await chromium.launch({
    env: { ...process.env, HOME: home },
    executablePath: process.env.CHROMIUM_PATH || '/usr/bin/chromium',
    args: ['--no-sandbox', '--disable-dev-shm-usage'],
    timeout: startupMs,
    handleSIGINT: !socketPath, handleSIGTERM: !socketPath, handleSIGHUP: !socketPath,
  });
  page = await browser.newPage({ viewport, hasTouch: true, isMobile: viewport.width < 600 });
  page.on('console', (m) => { if (m.type() === 'error' || m.type() === 'warning') report?.console.push(`${m.type()}: ${m.text()}`); });
  page.on('pageerror', (e) => report?.pageErrors.push(String(e)));
  page.on('requestfailed', (r) => report?.failedRequests.push(`${r.url()} ${r.failure()?.errorText}`));
}

async function drive({ url, viewport, reload, wait, steps, finalShot, cwd }) {
  report = { url, console: [], pageErrors: [], failedRequests: [], stepErrors: [], evals: [], shots: [] };
  try {
    if (!page) {
      // Playwright bounds launch; also bound creating the initial context/page.
      const timer = setTimeout(() => { console.error('browse: browser startup timed out'); process.exit(1); }, startupMs + 1000);
      try {
        opening = open(viewport);
        await opening;
      } catch (e) {
        await stopBrowser();
        throw e;
      } finally {
        clearTimeout(timer);
      }
    } else if (viewport) {
      await page.setViewportSize(viewport);
    }
    const navigation = { waitUntil: 'load', timeout: 30000 };
    if (url !== requestedUrl) {
      requestedUrl = undefined;
      status = (await page.goto(url, navigation))?.status();
      requestedUrl = url;
    } else if (reload) {
      status = (await page.reload(navigation))?.status();
    }
    report.status = status;
    await page.waitForTimeout(wait);
    for (const [i, s] of steps.entries()) {
      // A failed step (a selector that never shows up) is reported and the
      // script goes on, so one bad guess does not lose the rest of the run.
      try {
        if (s.tap) await page.touchscreen.tap(s.tap[0], s.tap[1]);
        else if (s.click) await page.click(s.click, { timeout: 5000 });
        else if (s.key) await page.keyboard.press(s.key);
        else if (s.type) await page.keyboard.type(s.type);
        else if (s.eval) report.evals.push(await page.evaluate(s.eval));
        else if (s.shot) { await page.screenshot({ path: resolve(cwd, s.shot) }); report.shots.push(s.shot); }
        else if (s.wait) { await page.waitForTimeout(s.wait); continue; }
      } catch (e) {
        report.stepErrors.push(`step ${i + 1} ${JSON.stringify(s)}: ${e.message.split('\n')[0]}`);
      }
      await page.waitForTimeout(s.wait ?? wait);
    }
    report.title = await page.title();
    report.finalUrl = page.url();
    if (finalShot) { await page.screenshot({ path: resolve(cwd, finalShot) }); report.shots.push(finalShot); }
    return report;
  } finally {
    report = undefined;
  }
}

async function stopBrowser() {
  // On forced exit Playwright's exit handler kills its Chromium process group.
  const timer = setTimeout(() => { console.error('browse: browser teardown timed out'); process.exit(1); }, teardownMs);
  try {
    await opening?.catch(() => {});
    await browser?.close();
  } finally {
    browser = page = opening = requestedUrl = undefined;
    if (fallbackHome) rmSync(fallbackHome, { recursive: true, force: true });
    fallbackHome = undefined;
    clearTimeout(timer);
  }
}

async function serve() {
  let busy = false;
  let stopping;
  const owner = Number(process.env.BROWSE_OWNER_PID);
  let lastCall = Date.now();
  const server = createServer(async (req, res) => {
    const reply = (result) => res.end(JSON.stringify(result));
    try {
      if (req.url === '/close') {
        res.once('finish', () => process.exit());
        await stop();
        reply({});
      } else if (busy || stopping) {
        reply({ error: 'browse session is busy or closing' });
      } else {
        busy = true;
        try {
          req.setEncoding('utf8');
          let body = '';
          for await (const chunk of req) body += chunk;
          if (stopping) throw new Error('browse session is closing');
          reply({ report: await drive(JSON.parse(body)) });
        } finally {
          busy = false;
          lastCall = Date.now();
        }
      }
    } catch (e) {
      reply({ error: e.message });
    }
  });
  function stop() {
    return stopping ??= (async () => {
      clearInterval(watch);
      try { await stopBrowser(); } finally { server.close(); }
    })();
  }
  server.listen(socketPath);
  await once(server, 'listening');
  // Also unlink on our own timeout/forced exit (server.close normally unlinks).
  process.once('exit', () => {
    if (server.listening) server.close();
  });
  // A runner normally closes us explicitly. Also handle abrupt runner exit;
  // manually scoped sessions without a runner expire after 15 idle minutes.
  const watch = setInterval(() => {
    if (owner > 0) {
      try { process.kill(owner, 0); } catch (e) { if (e.code === 'ESRCH') shutdown(); }
    } else if (!busy && Date.now() - lastCall > 15 * 60 * 1000) shutdown();
  }, 1000);
  function shutdown() { void stop().then(() => process.exit(), () => process.exit(1)); }
  for (const signal of ['SIGTERM', 'SIGINT', 'SIGHUP']) process.once(signal, shutdown);
}

function call(command, signal) {
  return new Promise((done, fail) => {
    const req = request({ socketPath, path: command.close ? '/close' : '/drive', method: 'POST', signal, agent: false }, async (res) => {
      try {
        res.setEncoding('utf8');
        let body = '';
        for await (const chunk of res) body += chunk;
        done(JSON.parse(body));
      } catch (e) { fail(e); }
    });
    // Bound connection establishment, not the action sequence (e.g. --wait).
    const timer = setTimeout(() => req.destroy(new Error('browse session connection timed out')), startupMs);
    req.on('socket', (socket) => socket.once('connect', () => clearTimeout(timer)));
    req.on('close', () => clearTimeout(timer));
    req.on('error', fail);
    req.end(JSON.stringify(command));
  });
}

async function scoped(command) {
  if (command.close) {
    try { return await call(command, AbortSignal.timeout(teardownMs + 1000)); }
    catch (e) { if (e.code === 'ENOENT') return {}; throw e; }
  }
  try { return await call(command); }
  catch (e) { if (e.code !== 'ENOENT') throw e; }
  mkdirSync(sessionDir, { recursive: true, mode: 0o700 });
  const child = spawn(process.execPath, [fileURLToPath(import.meta.url), '--session-server'], { detached: true, stdio: 'ignore' });
  let spawnError, exited = false;
  child.on('exit', () => { exited = true; });
  child.on('error', (e) => { spawnError = e; });
  child.unref();
  // Only retry while the socket does not exist; never replay page actions.
  const deadline = Date.now() + startupMs;
  while (Date.now() < deadline && !spawnError) {
    try { return await call(command); }
    catch (e) { if (e.code !== 'ENOENT') throw e; }
    if (exited) throw new Error('browse session server exited before listening');
    await delay(50);
  }
  child.kill();
  throw spawnError ?? new Error('browse session startup timed out');
}

try {
  if (process.argv[2] === '--session-server' && socketPath) {
    await serve();
  } else {
    const command = parseArgs(process.argv.slice(2));
    let result;
    if (socketPath) {
      const response = await scoped(command);
      if (response.error) throw new Error(response.error);
      result = response.report;
    } else if (!command.close) {
      try { result = await drive(command); } finally { await stopBrowser(); }
    }
    if (result) {
      console.log(JSON.stringify(result, null, 2));
      if (result.pageErrors.length || result.stepErrors.length || result.console.some((c) => c.startsWith('error'))) process.exitCode = 1;
    }
  }
} catch (e) {
  console.error(`browse: ${e.message}`);
  process.exitCode = 1;
}
