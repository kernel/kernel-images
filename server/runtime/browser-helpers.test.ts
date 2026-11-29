import assert from 'node:assert/strict';
import test from 'node:test';
import vm from 'node:vm';

import type { BrowserReplCdpClient } from './browser-cdp-client.ts';
import { BrowserHelpers } from './browser-helpers.ts';

function fakeElement({ visible }: { visible: boolean }) {
  return {
    isConnected: true,
    tagName: 'INPUT',
    getClientRects: () => (visible ? [{ width: 10, height: 10 }] : []),
    checkVisibility: () => visible,
  };
}

// Evaluates page-side helper expressions against a document whose
// querySelectorAll returns the supplied elements.
function helpersWithMatches(matches: unknown[]) {
  const page = vm.createContext({
    document: { querySelectorAll: () => matches },
    getComputedStyle: () => ({ display: 'block', visibility: 'visible', opacity: '1' }),
  });
  // The selector resolvers use only these client members.
  const client: Pick<BrowserReplCdpClient, 'sessionId' | 'ensureAttached' | 'evaluateInHelperWorld'> = {
    sessionId: 'session',
    async ensureAttached() {},
    async evaluateInHelperWorld<T>(expression: string): Promise<T> {
      return vm.runInContext(expression, page) as T;
    },
  };
  return new BrowserHelpers(client as BrowserReplCdpClient);
}

test('selector click reports not found when nothing matches the selector', async () => {
  const helpers = helpersWithMatches([]);
  await assert.rejects(
    helpers.click('a[href="https://example.com/x"]', { timeoutSec: 0 }),
    /^Error: click: selector "a\[href=\\"https:\/\/example\.com\/x\\"\]" was not actionable within 0s \(not found\)$/,
  );
});

test('selector click reports not visible when every match is hidden', async () => {
  const helpers = helpersWithMatches([fakeElement({ visible: false }), fakeElement({ visible: false })]);
  await assert.rejects(helpers.click('a', { timeoutSec: 0 }), /was not actionable within 0s \(not visible\)$/);
});

test('selector fillInput reports not found when nothing matches the selector', async () => {
  const helpers = helpersWithMatches([]);
  await assert.rejects(
    helpers.fillInput('input[name=missing]', 'text', { timeoutSec: 0 }),
    /^Error: fillInput: selector "input\[name=missing\]" was not editable within 0s \(not found\)$/,
  );
});

test('selector fillInput reports not visible when every match is hidden', async () => {
  const helpers = helpersWithMatches([fakeElement({ visible: false })]);
  await assert.rejects(
    helpers.fillInput('input', 'text', { timeoutSec: 0 }),
    /was not editable within 0s \(not visible\)$/,
  );
});

interface SentCommand {
  method: string;
  params: any;
}

// Records the CDP commands a helper sends. Selector resolution evaluates in
// the helper world and reports a ready element at (100, 50); anything sent
// to the page's own world is recorded so tests can assert it never happens.
function recordingHelpers() {
  const commands: SentCommand[] = [];
  const mainWorldEvaluations: string[] = [];
  const client = {
    sessionId: 'session',
    targetId: 'target',
    executionDeadlineMs: null,
    async ensureAttached() {},
    async evaluateInHelperWorld(expression: string) {
      if (expression.includes('resolveClickTarget')) return { status: 'ready', x: 100, y: 50 };
      if (expression.includes('resolveFillTarget')) return { status: 'ready' };
      return undefined;
    },
    async evaluate(_sessionId: string, expression: string) {
      mainWorldEvaluations.push(expression);
      return undefined;
    },
    async sessionCommand(method: string, params?: unknown) {
      commands.push({ method, params });
      if (method === 'Page.getLayoutMetrics') {
        return { cssLayoutViewport: { clientWidth: 800, clientHeight: 600 } };
      }
      return {};
    },
  };
  const helpers = new BrowserHelpers(client as unknown as BrowserReplCdpClient);
  helpers.waitMs = async () => {};
  return { helpers, commands, mainWorldEvaluations };
}

test('click moves the pointer along a path before pressing and releasing', async () => {
  const { helpers, commands } = recordingHelpers();
  await helpers.click('button');
  const mouse = commands.filter((command) => command.method === 'Input.dispatchMouseEvent');
  const moves = mouse.filter((command) => command.params.type === 'mouseMoved');
  assert.ok(moves.length >= 5, `expected a multi-step path, got ${moves.length} moves`);
  assert.deepEqual(
    mouse.slice(moves.length).map((command) => command.params.type),
    ['mousePressed', 'mouseReleased'],
  );
  assert.deepEqual(moves.at(-1)!.params, { type: 'mouseMoved', x: 100, y: 50, button: 'none', buttons: 0 });
  for (const move of moves) {
    assert.ok(move.params.x >= 0 && move.params.x < 800 && move.params.y >= 0 && move.params.y < 600);
  }
});

test('a second click on the same point does not move the pointer again', async () => {
  const { helpers, commands } = recordingHelpers();
  await helpers.click({ x: 100, y: 50 });
  commands.length = 0;
  await helpers.click({ x: 100, y: 50 });
  assert.deepEqual(
    commands.filter((command) => command.method === 'Input.dispatchMouseEvent').map((command) => command.params.type),
    ['mousePressed', 'mouseReleased'],
  );
});

test('fillInput types real key events and dispatches no synthetic page events', async () => {
  const { helpers, commands, mainWorldEvaluations } = recordingHelpers();
  await helpers.fillInput('input', 'hi there', { clearFirst: false });
  const keyDowns = commands.filter(
    (command) => command.method === 'Input.dispatchKeyEvent' && command.params.type === 'keyDown',
  );
  assert.equal(keyDowns.map((command) => command.params.key).join(''), 'hi there');
  assert.deepEqual(mainWorldEvaluations, []);
});

test('typeText sends key events instead of inserting text', async () => {
  const { helpers, commands } = recordingHelpers();
  await helpers.typeText('ok');
  assert.ok(!commands.some((command) => command.method === 'Input.insertText'));
  assert.deepEqual(
    commands.filter((command) => command.method === 'Input.dispatchKeyEvent').map((command) => command.params.type),
    ['keyDown', 'char', 'keyUp', 'keyDown', 'char', 'keyUp'],
  );
});

test('humanized typing pauses shrink to fit the execution deadline', async () => {
  const { helpers } = recordingHelpers();
  let slept = 0;
  helpers.waitMs = async (ms = 0) => {
    slept += ms;
  };
  helpers.executionDeadlineMs = Date.now() + 40_000;
  // About 80 seconds of planned typing.
  await helpers.typeText('word '.repeat(200));
  assert.ok(slept > 30_000 && slept <= 38_500, `slept ${slept}ms within a 40s deadline`);
});
