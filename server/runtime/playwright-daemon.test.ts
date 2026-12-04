import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { existsSync } from 'node:fs';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { createConnection } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setTimeout } from 'node:timers/promises';
import { pathToFileURL } from 'node:url';
import test from 'node:test';

test('socket readiness does not wait for cold browser-engine imports', { timeout: 10000 }, async t => {
  const dir = await mkdtemp(join(tmpdir(), 'playwright-startup-'));
  const socketPath = join(dir, 'daemon.sock');
  const started = join(dir, 'import-started');
  const release = join(dir, 'release-import');
  const loader = join(dir, 'loader.mjs');
  // Hold package evaluation until released, rather than depending on CPU load
  // or the speed of installed Playwright packages to reproduce cold startup.
  const engine = `
    import { existsSync, writeFileSync } from 'node:fs';
    import { setTimeout } from 'node:timers/promises';
    writeFileSync(${JSON.stringify(started)}, '');
    while (!existsSync(${JSON.stringify(release)})) await setTimeout(20);
    export const chromium = { connectOverCDP: async () => ({
      on() {}, isConnected() { return true; }, async close() {}
    }) };
    export const transform = async code => ({ code });
    export const Browser = null, CDPSession = null, Page = null;
  `;
  await writeFile(loader, `
    export async function resolve(specifier, context, nextResolve) {
      if (['playwright-core', 'patchright', 'esbuild'].includes(specifier)) {
        return { url: 'data:text/javascript,' + encodeURIComponent(${JSON.stringify(engine)}), shortCircuit: true };
      }
      if (['./page-target-id-cache', './webmcp'].includes(specifier)) specifier += '.ts';
      return nextResolve(specifier, context);
    }
  `);
  const child = spawn(process.execPath, [
    '--experimental-loader', pathToFileURL(loader).href,
    new URL('./playwright-daemon.ts', import.meta.url).pathname,
  ], { env: { ...process.env, PLAYWRIGHT_DAEMON_SOCKET: socketPath }, stdio: ['ignore', 'ignore', 'pipe'] });
  let stderr = '';
  child.stderr.on('data', chunk => { stderr += chunk; });
  const exited = once(child, 'exit');
  t.after(async () => {
    child.kill('SIGKILL');
    await exited;
    await rm(dir, { recursive: true, force: true });
  });
  const deadline = performance.now() + 4000;
  while ((!existsSync(started) || !existsSync(socketPath)) && performance.now() < deadline && child.exitCode === null) {
    await setTimeout(20);
  }
  assert.ok(existsSync(started), `engine import was not exercised: ${stderr}`);
  assert.ok(existsSync(socketPath), `socket blocked by engine initialization: ${stderr}`);
  const socket = createConnection(socketPath);
  try {
    await once(socket, 'connect');
  } finally {
    socket.destroy();
  }
  await writeFile(release, '');
  const connectedDeadline = performance.now() + 2000;
  while (!stderr.includes('CDP connection established') && performance.now() < connectedDeadline) {
    await setTimeout(20);
  }
  assert.match(stderr, /CDP connection established/);
});

// Starts the daemon against a stubbed browser engine and returns a function
// that runs one call, plus everything the daemon wrote to stderr.
async function startDaemon(t: test.TestContext) {
  const dir = await mkdtemp(join(tmpdir(), 'playwright-console-'));
  const socketPath = join(dir, 'daemon.sock');
  const loader = join(dir, 'loader.mjs');
  const engine = `
    const context = { pages: () => [], newPage: async () => page, newCDPSession: async () => { throw new Error('no cdp'); } };
    const page = { context: () => context, isClosed: () => false };
    export const chromium = { connectOverCDP: async () => ({
      on() {}, isConnected() { return true; }, async close() {},
      contexts: () => [], newContext: async () => context,
    }) };
    export const transform = async code => ({ code });
    export const Browser = null, CDPSession = null, Page = null;
  `;
  await writeFile(loader, `
    export async function resolve(specifier, context, nextResolve) {
      if (['playwright-core', 'patchright', 'esbuild'].includes(specifier)) {
        return { url: 'data:text/javascript,' + encodeURIComponent(${JSON.stringify(engine)}), shortCircuit: true };
      }
      if (['./page-target-id-cache', './webmcp'].includes(specifier)) specifier += '.ts';
      return nextResolve(specifier, context);
    }
  `);
  const child = spawn(process.execPath, [
    '--expose-gc',
    '--experimental-loader', pathToFileURL(loader).href,
    new URL('./playwright-daemon.ts', import.meta.url).pathname,
  ], { env: { ...process.env, PLAYWRIGHT_DAEMON_SOCKET: socketPath }, stdio: ['ignore', 'pipe', 'pipe'] });
  // Only stderr reaches service logs; the API discards the daemon's stdout.
  const streams = { output: '' };
  child.stdout.resume();
  child.stderr.on('data', chunk => { streams.output += chunk; });
  const exited = once(child, 'exit');
  t.after(async () => {
    child.kill('SIGKILL');
    await exited;
    await rm(dir, { recursive: true, force: true });
  });
  const deadline = performance.now() + 4000;
  while (!existsSync(socketPath) && performance.now() < deadline && child.exitCode === null) {
    await setTimeout(20);
  }
  assert.ok(existsSync(socketPath), `daemon did not start: ${streams.output}`);

  const socket = createConnection(socketPath);
  t.after(() => socket.destroy());
  await once(socket, 'connect');
  let received = '';
  socket.on('data', chunk => { received += chunk; });
  let n = 0;
  const call = async (code: string, timeoutMs?: number) => {
    const id = `call-${++n}`;
    socket.write(JSON.stringify({ id, code, timeout_ms: timeoutMs }) + '\n');
    const callDeadline = performance.now() + 10000;
    for (;;) {
      // Only complete lines: a large response can arrive in several chunks.
      const line = received.split('\n').slice(0, -1).find(l => l.includes(`"id":"${id}"`));
      if (line) return JSON.parse(line);
      assert.ok(performance.now() < callDeadline, `no response for ${id}: ${streams.output}`);
      await setTimeout(20);
    }
  };
  return { call, streams, child, exited };
}

const marker = 'synthetic_console_marker_0123456789';

test('console output is returned per stream and never written to daemon stderr', { timeout: 10000 }, async t => {
  const { call, streams } = await startDaemon(t);

  const ok = await call(`
    console.log('token', ${JSON.stringify(marker)});
    console.info('info');
    console.warn('warned');
    console.error('err', { n: 1 });
    process.stdout.write('raw-${marker}\\n');
    globalThis.console.log('global-${marker}');
    return 1;
  `);
  assert.equal(ok.success, true);
  assert.equal(ok.stdout, `token ${marker}\ninfo\n`);
  assert.equal(ok.stderr, `warned\nerr { n: 1 }\n`);

  const failed = await call(`console.log('before throw'); throw new Error('boom');`);
  assert.equal(failed.success, false);
  assert.equal(failed.stdout, 'before throw\n');
  assert.equal(failed.stderr, undefined, 'the stack trace stays in its own field');
  assert.match(failed.stack, /boom/);

  const timedOut = await call(`console.log('partial'); await new Promise(() => {});`, 200);
  assert.equal(timedOut.timed_out, true);
  assert.equal(timedOut.stdout, 'partial\n');

  const quiet = await call(`return 2;`);
  assert.equal(quiet.stdout, undefined);
  assert.equal(quiet.stderr, undefined);

  await setTimeout(100);
  assert.ok(!streams.output.includes(marker), `customer output reached daemon stderr: ${streams.output}`);
  assert.ok(!streams.output.includes('before throw') && !streams.output.includes('partial'));
});

test('console output is capped across both streams', { timeout: 30000 }, async t => {
  const { call } = await startDaemon(t);
  const big = await call(`console.log('x'.repeat(2 * 1024 * 1024)); console.error('after'); return 1;`);
  assert.equal(big.success, true);
  assert.match(big.stdout, /^x{1048576}\n\[console output truncated at 1048576 bytes\]\n$/);
  assert.equal(big.stderr, undefined);

  // stdout exactly fills the cap; the stderr write after it is dropped without
  // giving stderr a notice of its own.
  const full = await call(`console.log('z'.repeat(1024 * 1024 - 1)); console.error('after'); return 1;`);
  assert.match(full.stdout, /^z{1048575}\n\[console output truncated at 1048576 bytes\]\n$/);
  assert.equal(full.stderr, undefined);

  const exact = await call(`console.log('w'.repeat(1024 * 1024 - 1)); return 1;`);
  assert.match(exact.stdout, /^w{1048575}\n$/, 'output that exactly fills the cap is not marked truncated');
});

test('output after a call ends is dropped and its buffers are released', { timeout: 20000 }, async t => {
  const { call, streams } = await startDaemon(t);

  await call(`setTimeout(() => console.log('late-${marker}'), 50); return 1;`);
  await setTimeout(100);
  const next = await call(`return 2;`);
  assert.equal(next.stdout, undefined, 'late output must not be attributed to a later call');

  // Keep every call's console reachable, as a page listener that logs would.
  for (let i = 0; i < 20; i++) {
    await call(`(globalThis.kept ??= []).push(console); console.log('y'.repeat(1024 * 1024)); return 1;`);
  }
  const retained = await call(`gc(); return process.memoryUsage().arrayBuffers;`);
  assert.ok(retained.result < 10 * 1024 * 1024, `captured output was retained: ${retained.result} bytes`);
  assert.ok(!streams.output.includes(marker));
});

test('unhandled errors log daemon frame locations only and leave the daemon running', { timeout: 10000 }, async t => {
  const { call, streams, child, exited } = await startDaemon(t);

  // A rejection that settles after the call has returned, one raised by a
  // customer-named function, one with a crafted stack and one whose value
  // throws when inspected.
  const rejected = await call(`
    Promise.reject(new Error(${JSON.stringify(marker)}));
    async function ${marker}() { throw new Error('named'); }
    ${marker}();
    const crafted = new Error('crafted');
    const daemonFile = ${JSON.stringify(import.meta.url.replace('.test.ts', '.ts'))};
    crafted.stack = 'Error: x\\n    at ${marker} (' + daemonFile + ':1:1)\\n    at ${marker}:2:2\\n    at node:${marker}:3:3\\n    at ' + daemonFile + ':12345678901234567890:4';
    Promise.reject(crafted);
    Promise.reject({ [Symbol.for('nodejs.util.inspect.custom')]() { throw new Error('inspect'); } });
    return 3;
  `);
  assert.equal(rejected.result, 3);
  assert.equal(rejected.stderr, undefined, 'rejections are not reported to the call');

  const after = await call(`return 4;`);
  assert.equal(after.result, 4, 'a stray rejection must not stop the daemon');
  assert.equal(child.exitCode, null);
  assert.match(streams.output, /unhandled promise rejection \(details omitted\)\n    at file:\/\/\/\S+playwright-daemon\.ts:1:1\n/);
  assert.ok(!streams.output.includes('12345678901234567890'), 'frame numbers are length-limited');

  await call(`setTimeout(() => { throw new Error(${JSON.stringify(marker)}); }, 10); return 5;`);
  await exited;
  assert.match(streams.output, /uncaught exception \(details omitted\), exiting\n/);
  assert.ok(!streams.output.includes(marker), `customer text reached daemon stderr: ${streams.output}`);
  assert.ok(!/\n\n/.test(streams.output), 'no blank lines for errors without daemon frames');
});
