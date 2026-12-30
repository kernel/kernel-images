import assert from 'node:assert/strict';
import test from 'node:test';
import { inspect } from 'node:util';
import vm from 'node:vm';

import type { AXNode } from './accessibility-snapshot.ts';
import type { BrowserReplCdpClient } from './browser-cdp-client.ts';
import { BrowserHelpers } from './browser-helpers.ts';

function snapshotHelpers(nodes: AXNode[]) {
  const commands: string[] = [];
  const client: Pick<BrowserReplCdpClient, 'ensureAttached' | 'sessionCommand'> = {
    async ensureAttached() {},
    async sessionCommand<T>(method: string) {
      commands.push(method);
      return { nodes } as T;
    },
  };
  const helpers = new BrowserHelpers(client as BrowserReplCdpClient);
  helpers.pageInfo = async () => ({ url: 'https://example.com/', title: 'Checkout' });
  return { helpers, commands };
}

function ax(id: number, role: string, name = '', extra: Partial<AXNode> = {}): AXNode {
  return { nodeId: String(id), backendDOMNodeId: id, ignored: false, role: { value: role }, name: { value: name }, ...extra };
}

test('snapshot inspection hides redundant child text without changing structured nodes', async () => {
  const { helpers } = snapshotHelpers([
    ax(1, 'button', 'Submit', { childIds: ['2'] }),
    ax(2, 'StaticText', 'Submit', { parentId: '1' }),
    ax(3, 'StaticText', 'Submit'),
    ax(4, 'textbox', '  Email   address ', { value: { value: 'a"b\nc' } }),
    ax(5, 'checkbox', 'All', { properties: [
      { name: 'checked', value: { value: 'mixed' } },
      { name: 'disabled', value: { value: true } },
    ] }),
    ax(6, 'button', 'Menu', { properties: [{ name: 'expanded', value: { value: false } }] }),
    ax(7, 'none', '', { ignored: true }),
    ax(8, 'StaticText', 'No backend', { backendDOMNodeId: undefined }),
  ]);
  const snapshot = await helpers.accessibilitySnapshot();
  assert.equal(inspect(snapshot), [
    '"Checkout" "https://example.com/"',
    '[1] button "Submit"',
    '[3] StaticText "Submit"',
    '[4] textbox "Email address" value="a\\"b\\nc"',
    '[5] checkbox "All" checked=mixed disabled',
    '[6] button "Menu" expanded=false',
  ].join('\n'));
  assert.equal(inspect(snapshot, { maxArrayLength: 2 }).split('\n').at(-1), '… 3 more nodes');
  assert.equal(snapshot.nodes.length, 6);
  assert.deepEqual(snapshot.nodes[1], { backendNodeId: 2, role: 'StaticText', name: 'Submit' });
  assert.deepEqual(JSON.parse(JSON.stringify(snapshot)), snapshot);
  assert.deepEqual(await helpers.accessibilitySnapshot({ interactive: false }), snapshot);
});

test('interactive snapshot keeps controls, context and feedback using only the original AX response', async () => {
  const focusable = [{ name: 'focusable', value: { value: true } }];
  const { helpers, commands } = snapshotHelpers([
    ax(1, 'RootWebArea', '', { properties: focusable, childIds: ['2'] }),
    ax(2, 'main', '', { properties: focusable, childIds: ['3', '4', '5'] }),
    ax(3, 'StaticText', 'Article body', { parentId: '2' }),
    ax(4, 'heading', 'Sign up', { parentId: '2' }),
    ax(5, 'form', 'Signup', { parentId: '2', childIds: ['6'] }),
    ax(6, 'button', 'Go', { parentId: '5', properties: [{ name: 'disabled', value: { value: true } }] }),
    ax(7, 'navigation', 'Empty'),
    ax(8, 'generic', '', { properties: focusable, childIds: ['9'] }),
    ax(9, 'StaticText', 'Open', { parentId: '8' }),
    ax(10, 'generic', '', { properties: [...focusable, { name: 'editable', value: { value: 'richtext' } }] }),
    ax(11, 'alert', '', { childIds: ['12'] }),
    ax(12, 'none', '', { ignored: true, parentId: '11', childIds: ['13'] }),
    ax(13, 'StaticText', 'Invalid email', { parentId: '12' }),
    ax(14, 'generic', '', { properties: [{ name: 'live', value: { value: 'polite' } }], childIds: ['15'] }),
    ax(15, 'StaticText', 'Saving', { parentId: '14' }),
    ax(16, 'generic', '', { properties: [{ name: 'live', value: { value: 'off' } }] }),
    ax(17, 'dialog', '', { childIds: ['18'] }),
    ax(18, 'StaticText', 'Are you sure?', { parentId: '17' }),
  ]);
  const snapshot = await helpers.accessibilitySnapshot({ interactive: true });
  assert.deepEqual(commands, ['Accessibility.getFullAXTree']);
  assert.deepEqual(snapshot.nodes.map(n => n.backendNodeId), [2, 4, 5, 6, 8, 9, 10, 11, 13, 14, 15, 17, 18]);
});

test('interactive snapshot drops prose from focus wrappers but keeps text in rich editors', async () => {
  const focus = { name: 'focusable', value: { value: true } };
  const edit = { name: 'editable', value: { value: 'richtext' } };
  const { helpers } = snapshotHelpers([
    ax(1, 'generic', '', { properties: [focus], childIds: ['2', '4'] }),
    ax(2, 'paragraph', '', { parentId: '1', childIds: ['3'] }),
    ax(3, 'StaticText', 'Body text', { parentId: '2' }),
    ax(4, 'generic', '', { parentId: '1', properties: [focus, edit], childIds: ['5', '7'] }),
    ax(5, 'paragraph', '', { parentId: '4', properties: [edit], childIds: ['6'] }),
    ax(6, 'StaticText', 'Draft', { parentId: '5', properties: [edit] }),
    ax(7, 'link', 'Details', { parentId: '4' }),
  ]);
  const snapshot = await helpers.accessibilitySnapshot({ interactive: true });
  assert.deepEqual(snapshot.nodes.map(n => n.backendNodeId), [1, 4, 6, 7]);
});

test('snapshot validates options before contacting the browser', async () => {
  const { helpers, commands } = snapshotHelpers([]);
  // @ts-expect-error REPL callers can supply non-boolean options.
  await assert.rejects(helpers.accessibilitySnapshot({ interactive: 'yes' }), /interactive must be a boolean/);
  // @ts-expect-error Unknown options should fail at runtime.
  await assert.rejects(helpers.accessibilitySnapshot({ typo: true }), /unknown option: typo/);
  assert.deepEqual(commands, []);
});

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
function recordingHelpers(clickResults: Array<Record<string, unknown>> = [], random?: () => number) {
  const commands: SentCommand[] = [];
  const mainWorldEvaluations: string[] = [];
  const client = {
    sessionId: 'session',
    targetId: 'target',
    executionDeadlineMs: null,
    async ensureAttached() {},
    async evaluateInHelperWorld(expression: string) {
      if (expression.includes('resolveClickTarget')) {
        const result = clickResults.length > 1 ? clickResults.shift() : clickResults[0];
        commands.push({ method: 'resolveClickTarget', params: result });
        return result ?? { status: 'ready', x: 100, y: 50 };
      }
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
  const helpers = new BrowserHelpers(client as unknown as BrowserReplCdpClient, random);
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

test('click presses only once the target is under the parked pointer', async () => {
  // Resolve, check at the pointer, resolve again, check again.
  const { helpers, commands } = recordingHelpers([
    { status: 'ready', x: 100, y: 50 },
    { status: 'off target' },
    { status: 'ready', x: 300, y: 200 },
    { status: 'ready', x: 300, y: 200 },
  ]);
  await helpers.click('button');
  const sequence = commands
    .filter((command) => command.method === 'resolveClickTarget' || command.params?.type === 'mousePressed')
    .map((command) => command.method === 'resolveClickTarget' ? command.params.status : 'press');
  assert.deepEqual(sequence, ['ready', 'off target', 'ready', 'ready', 'press']);
  const press = commands.find((command) => command.params?.type === 'mousePressed')!;
  assert.deepEqual([press.params.x, press.params.y], [300, 200]);
});

test('scroll rejects non-finite coordinates before moving the pointer', async () => {
  const { helpers, commands } = recordingHelpers();
  await assert.rejects(helpers.scroll(Number.NaN, 10), /scroll: x and y must be finite/);
  assert.deepEqual(commands, []);
});

// Runs fn against a fake clock where every CDP command takes ackMs and
// waitMs advances the clock instead of sleeping. Returns the keyDown times.
async function typeWithFakeClock(text: string, ackMs: number, deadlineInMs: number | null, random?: () => number) {
  const realNow = Date.now;
  let now = 1_000_000;
  Date.now = () => now;
  try {
    const { helpers, commands } = recordingHelpers([], random);
    const keyDowns: number[] = [];
    const client = (helpers as any).client;
    const send = client.sessionCommand;
    client.sessionCommand = async (method: string, params?: any) => {
      if (method === 'Input.dispatchKeyEvent' && params?.type === 'keyDown') keyDowns.push(now);
      now += ackMs;
      return send(method, params);
    };
    helpers.waitMs = async (ms = 0) => {
      now += ms;
    };
    const start = now;
    helpers.executionDeadlineMs = deadlineInMs === null ? null : start + deadlineInMs;
    await helpers.typeText(text);
    return { elapsed: now - start, keyDowns, commands };
  } finally {
    Date.now = realNow;
  }
}

test('humanized typing fits the execution deadline including command time', async () => {
  // 120 printable characters at 3 commands each take 3.6s of acknowledgements.
  const { elapsed } = await typeWithFakeClock('typing '.repeat(17) + 'x', 10, 5_000);
  assert.ok(elapsed <= 4_500, `typing took ${elapsed}ms within a 5s deadline`);
});

test('command acknowledgement time counts toward the typing cadence', async () => {
  // A random source near 1 picks the slowest planned interval, 119ms.
  const { keyDowns } = await typeWithFakeClock('abcdefghij', 10, null, () => 0.999);
  for (let index = 1; index < keyDowns.length; index++) {
    assert.equal(keyDowns[index] - keyDowns[index - 1], 119);
  }
});

test('click gives up on a target that left the pointer once its timeout passes', async () => {
  const { helpers, commands } = recordingHelpers([
    { status: 'ready', x: 100, y: 50 },
    { status: 'off target' },
  ]);
  await assert.rejects(
    helpers.click('button', { timeoutSec: 0 }),
    /^Error: click: selector "button" was not actionable within 0s \(off target\)$/,
  );
  assert.ok(!commands.some((command) => command.params?.type === 'mousePressed'));
});

test('default fillInput fits the execution deadline including clearing', async () => {
  const realNow = Date.now;
  let now = 1_000_000;
  Date.now = () => now;
  try {
    const { helpers } = recordingHelpers();
    const client = (helpers as any).client;
    const send = client.sessionCommand;
    client.sessionCommand = async (method: string, params?: any) => {
      now += 10;
      return send(method, params);
    };
    helpers.waitMs = async (ms = 0) => {
      now += ms;
    };
    const start = now;
    helpers.executionDeadlineMs = start + 3_000;
    // 75 printable characters plus four clearing commands take 2.29s of
    // acknowledgements at 10ms each.
    await helpers.fillInput('input', 'x'.repeat(75));
    assert.ok(now - start <= 2_500, `fillInput took ${now - start}ms within a 3s deadline`);
  } finally {
    Date.now = realNow;
  }
});

test('click presses where the pointer stopped while the target is still under it', async () => {
  // The target shifted on hover, so its center moved, but it is still under
  // the pointer.
  const { helpers, commands } = recordingHelpers([
    { status: 'ready', x: 100, y: 50 },
    { status: 'ready', x: 104, y: 50 },
  ]);
  await helpers.click('button', { timeoutSec: 0 });
  assert.equal(commands.filter((command) => command.method === 'resolveClickTarget').length, 2);
  const press = commands.find((command) => command.params?.type === 'mousePressed')!;
  assert.deepEqual([press.params.x, press.params.y], [100, 50]);
});

test('the parked-pointer check hit-tests the pointer coordinates', async () => {
  let checked: unknown = null;
  const { helpers } = recordingHelpers();
  const client = (helpers as any).client;
  client.evaluateInHelperWorld = async (expression: string) => {
    const at = expression.match(/, (null|\{[^}]*\})\)$/)?.[1];
    if (at && at !== 'null') checked = JSON.parse(at);
    return { status: 'ready', x: 100, y: 50 };
  };
  await helpers.click('button');
  assert.deepEqual(checked, { x: 100, y: 50 });
});

test('fillInput clearing spends no time the typing would need', async () => {
  const realNow = Date.now;
  let now = 1_000_000;
  Date.now = () => now;
  try {
    const { helpers } = recordingHelpers();
    const client = (helpers as any).client;
    const send = client.sessionCommand;
    // Clearing an empty field is acknowledged in 1ms per command; inserting
    // a character takes 30ms, and its key-down and key-up 1ms each.
    client.sessionCommand = async (method: string, params?: any) => {
      now += params?.type === 'char' ? 30 : 1;
      return send(method, params);
    };
    helpers.waitMs = async (ms = 0) => {
      now += ms;
    };
    const start = now;
    helpers.executionDeadlineMs = start + 3_000;
    await helpers.fillInput('input', 'x'.repeat(75));
    assert.ok(now - start <= 2_500, `fillInput took ${now - start}ms within a 3s deadline`);
  } finally {
    Date.now = realNow;
  }
});

function keyEvents(commands: SentCommand[]) {
  return commands
    .filter((command) => command.method === 'Input.dispatchKeyEvent')
    .map((command) => `${command.params.type}:${command.params.key}:${command.params.modifiers ?? 0}:${command.params.code}`);
}

test('a run of shifted characters is typed with Shift held throughout', async () => {
  const { helpers, commands } = recordingHelpers();
  await helpers.typeText('B!c');
  assert.deepEqual(keyEvents(commands), [
    'rawKeyDown:Shift:8:ShiftLeft',
    'keyDown:B:8:KeyB', 'char:B:8:KeyB', 'keyUp:B:8:KeyB',
    'keyDown:!:8:Digit1', 'char:!:8:Digit1', 'keyUp:!:8:Digit1',
    'keyUp:Shift:0:ShiftLeft',
    'keyDown:c:0:KeyC', 'char:c:0:KeyC', 'keyUp:c:0:KeyC',
  ]);
  const bang = commands.find((command) => command.params?.key === '!')!;
  assert.equal(bang.params.windowsVirtualKeyCode, 49);
});

test('pressKey types a shifted character with Shift held', async () => {
  const { helpers, commands } = recordingHelpers();
  await helpers.pressKey('B');
  assert.deepEqual(keyEvents(commands), [
    'rawKeyDown:Shift:8:ShiftLeft', 'keyDown:B:8:KeyB', 'char:B:8:KeyB', 'keyUp:B:8:KeyB', 'keyUp:Shift:0:ShiftLeft',
  ]);
});

// Makes the keyDown for `key` fail, as a closed connection or command
// timeout would.
function failKeyDown(helpers: BrowserHelpers, key: string) {
  const client = (helpers as any).client;
  const send = client.sessionCommand;
  client.sessionCommand = async (method: string, params?: any) => {
    if (params?.type === 'keyDown' && params.key === key) throw new Error('keyDown failed');
    return send(method, params);
  };
}

test('a failed shifted key press releases Shift', async () => {
  const { helpers, commands } = recordingHelpers();
  failKeyDown(helpers, 'B');
  await assert.rejects(helpers.pressKey('B'), /^Error: keyDown failed$/);
  assert.deepEqual(keyEvents(commands), ['rawKeyDown:Shift:8:ShiftLeft', 'keyUp:Shift:0:ShiftLeft']);
});

test('failed typing in a shifted run releases Shift', async () => {
  const { helpers, commands } = recordingHelpers();
  failKeyDown(helpers, 'B');
  await assert.rejects(helpers.typeText('ABc'), /^Error: keyDown failed$/);
  assert.equal(keyEvents(commands).at(-1), 'keyUp:Shift:0:ShiftLeft');
  assert.ok(!keyEvents(commands).some((event) => event.includes(':c:')));
});

test('a shortcut with a capital letter keeps its modifiers as given', async () => {
  const { helpers, commands } = recordingHelpers();
  await helpers.pressKey('A', ['Control']);
  assert.ok(!keyEvents(commands).some((event) => event.includes('Shift')));
});

test('a Windows line break is typed as one Enter', async () => {
  const { helpers, commands } = recordingHelpers();
  await helpers.typeText('a\r\nb');
  assert.deepEqual(
    keyEvents(commands).filter((event) => event.startsWith('keyDown')).map((event) => event.split(':')[1]),
    ['a', 'Enter', 'b'],
  );
});

test('instant typing inserts the text with one command', async () => {
  const { helpers, commands } = recordingHelpers();
  await helpers.typeText('x\r\ny'.repeat(1000), { instant: true });
  assert.deepEqual(commands.map((command) => command.method), ['Input.insertText']);
  assert.equal(commands[0].params.text, 'x\ny'.repeat(1000));
  await assert.rejects(helpers.typeText('x', { instant: 'yes' } as any), /typeText: instant must be a boolean/);
});

test('instant fillInput clears the field and inserts the text', async () => {
  const { helpers, commands } = recordingHelpers();
  await helpers.fillInput('input', 'hello', { instant: true });
  assert.deepEqual(
    commands.filter((command) => command.method.startsWith('Input.')).map((command) => command.method === 'Input.insertText'
      ? 'insert' : `${command.params.type}:${command.params.key}`),
    ['rawKeyDown:a', 'keyUp:a', 'keyDown:Backspace', 'keyUp:Backspace', 'insert'],
  );
});

test('typing does not pause after the last key', async () => {
  const realNow = Date.now;
  let now = 1_000_000;
  Date.now = () => now;
  try {
    const { helpers } = recordingHelpers();
    const client = (helpers as any).client;
    const send = client.sessionCommand;
    let lastCommandEnd = 0;
    client.sessionCommand = async (method: string, params?: any) => {
      now += 10;
      lastCommandEnd = now;
      return send(method, params);
    };
    helpers.waitMs = async (ms = 0) => {
      now += ms;
    };
    await helpers.typeText('abc');
    assert.equal(now, lastCommandEnd);
  } finally {
    Date.now = realNow;
  }
});

test('shifted typing fits the execution deadline including Shift', async () => {
  // A 119ms first interval held for 77ms, then 48 intervals of 80ms, then
  // near-maximum Shift pauses. 49 capitals at five commands each take 2.45s
  // of acknowledgements, so the first key cannot afford any pause.
  const draws = [0.9999, 0.999, ...Array.from({ length: 48 }, () => [0.43, 0.5]).flat(), 0.5];
  const random = () => draws.shift() ?? 0.999;
  const { elapsed } = await typeWithFakeClock('ABCDEFG'.repeat(7), 10, 3_000, random);
  assert.ok(elapsed <= 2_500, `typing took ${elapsed}ms within a 3s deadline`);
});

test('without a deadline the first key keeps its pauses', async () => {
  const { keyDowns } = await typeWithFakeClock('ab', 10, null, () => 0.999);
  // keyDown, char and keyUp take 30ms; the 119ms interval leaves the rest.
  assert.equal(keyDowns[1] - keyDowns[0], 119);
});

test('under a roomy deadline the first key keeps its pauses', async () => {
  const { keyDowns } = await typeWithFakeClock('ab', 10, 60_000, () => 0.999);
  assert.equal(keyDowns[1] - keyDowns[0], 119);
});

test('Shift pauses do not count as command acknowledgement time', async () => {
  // Commands take the assumed 15ms each, and the deadline leaves time for
  // all 128 of them plus 100ms beyond the unhurried typing time. Counting
  // the early capital's Shift pauses as acknowledgement time would project
  // them over every later command and scale the remaining pauses down.
  const text = 'aB' + 'c'.repeat(40);
  const unhurried = await typeWithFakeClock(text, 15, null, () => 0.999);
  const deadline = unhurried.elapsed + 500 + 1_000 + 128 * 15 + 100;
  const { keyDowns } = await typeWithFakeClock(text, 15, deadline, () => 0.999);
  assert.deepEqual(keyDowns, unhurried.keyDowns);
});

test('mixed-case typing reserves time for the commands Shift adds', async () => {
  // 30 lowercase letters then 71 capitals at 10ms per command take 4.45s of
  // acknowledgements; slow, long-held keys would spend the margin early.
  const { elapsed } = await typeWithFakeClock('a'.repeat(30) + 'A'.repeat(71), 10, 5_000, () => 0.999);
  assert.ok(elapsed <= 4_500, `typing took ${elapsed}ms within a 5s deadline`);
});

test('the backend node guard rejects another world without calling into its Error', async () => {
  let errorCalls = 0;
  const page = vm.createContext({});
  vm.runInContext('globalThis.Error = function () {}', page);
  page.Error = function () {
    errorCalls++;
  };
  let declaration = '';
  const client = {
    sessionId: 'session',
    async withHelperWorld<T>(fn: (world: { contextId: number; marker: string }) => Promise<T>) {
      return fn({ contextId: 1, marker: '__helperWorldMarker' });
    },
    async sessionCommand(method: string, params?: any) {
      if (method === 'DOM.resolveNode') return { object: { objectId: 'node' } };
      if (method !== 'Runtime.callFunctionOn') return {};
      declaration = params.functionDeclaration;
      try {
        return { result: { type: 'object', value: vm.runInContext(`(${declaration})`, page)() } };
      } catch (thrown) {
        // CDP reports a thrown string by value, with no description.
        return {
          result: { type: typeof thrown, value: thrown },
          exceptionDetails: { text: 'Uncaught', exception: { type: typeof thrown, value: thrown } },
        };
      }
    },
  };
  const helpers = new BrowserHelpers(client as unknown as BrowserReplCdpClient);
  await assert.rejects(
    (helpers as any).callOnBackendNode(7, 'function () { return 1; }'),
    /^Error: Cannot find context with specified id$/,
  );
  assert.equal(errorCalls, 0);
  assert.ok(!/\bError\b/.test(declaration.replace('function () { return 1; }', '')));
});

test('the check at the parked pointer ignores matches the hover revealed', async () => {
  const rect = { x: 0, y: 0, left: 0, top: 0, right: 200, bottom: 100, width: 200, height: 100 };
  const target = {
    ...fakeElement({ visible: true }),
    matches: () => false,
    getAttribute: () => null,
    scrollIntoView() {},
    getBoundingClientRect: () => rect,
  };
  const revealed = fakeElement({ visible: true });
  let hovered = false;
  const page = vm.createContext({
    WeakRef,
    ShadowRoot: class {},
    innerWidth: 800,
    innerHeight: 600,
    requestAnimationFrame: (fn: () => void) => setImmediate(fn),
    getComputedStyle: () => ({ display: 'block', visibility: 'visible', opacity: '1' }),
    document: {
      querySelectorAll: () => (hovered ? [target, revealed] : [target]),
      elementFromPoint: () => target,
    },
  });
  const client = {
    sessionId: 'session',
    executionDeadlineMs: null,
    async ensureAttached() {},
    async evaluateInHelperWorld<T>(expression: string): Promise<T> {
      return vm.runInContext(expression, page) as T;
    },
    async sessionCommand(method: string, params?: any) {
      if (method === 'Input.dispatchMouseEvent' && params.type === 'mouseMoved') hovered = true;
      if (method === 'Page.getLayoutMetrics') return { cssLayoutViewport: { clientWidth: 800, clientHeight: 600 } };
      return {};
    },
  };
  const helpers = new BrowserHelpers(client as unknown as BrowserReplCdpClient);
  helpers.waitMs = async () => {};
  await helpers.click('.menu', { timeoutSec: 0 });
});
