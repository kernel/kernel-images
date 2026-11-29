import assert from 'node:assert/strict';
import test from 'node:test';

import { BrowserReplCdpClient } from './browser-cdp-client.ts';

// A client attached to `session-1` whose session commands are answered by
// `respond` and recorded, without opening a DevTools connection.
function attachedClient(respond: (method: string, params: any) => unknown) {
  const client = new BrowserReplCdpClient('ws://127.0.0.1:1');
  const commands: Array<{ method: string; params: any }> = [];
  client.sessionId = 'session-1';
  client.targetId = 'target-1';
  client.ensureAttached = async () => {};
  const answer = async (method: string, params?: unknown) => {
    commands.push({ method, params });
    return respond(method, params);
  };
  client.sessionCommand = answer as typeof client.sessionCommand;
  client.send = ((method: string, params?: unknown) => answer(method, params)) as typeof client.send;
  return { client, commands };
}

function emit(client: BrowserReplCdpClient, method: string, params: unknown, sessionId = 'session-1') {
  (client as any).onEvent(method, params, sessionId);
}

function worldResponder() {
  let nextContextId = 10;
  return (method: string, params: any) => {
    if (method === 'Page.getFrameTree') return { frameTree: { frame: { id: 'frame-1' } } };
    if (method === 'Page.createIsolatedWorld') return { executionContextId: nextContextId++ };
    if (method === 'Runtime.evaluate') return { result: { type: 'number', value: params.contextId } };
    return {};
  };
}

test('attaching enables page domains without the Runtime domain', async () => {
  const { client, commands } = attachedClient(() => ({}));
  await (client as any).enableDomains('session-1');
  assert.deepEqual(commands.map((command) => command.method), ['Page.enable', 'DOM.enable', 'Network.enable']);
});

test('helper evaluation reuses one isolated world per document', async () => {
  const { client, commands } = attachedClient(worldResponder());
  assert.equal(await client.evaluateInHelperWorld('1'), 10);
  assert.equal(await client.evaluateInHelperWorld('2'), 10);
  const world = commands.filter((command) => command.method === 'Page.createIsolatedWorld');
  assert.equal(world.length, 1);
  assert.equal(world[0].params.frameId, 'frame-1');

  // Same-document and child-frame navigations keep the world.
  emit(client, 'Page.frameNavigated', { frame: { id: 'child', parentId: 'frame-1' } });
  assert.equal(await client.evaluateInHelperWorld('3'), 10);

  // A main-frame navigation replaces the document, and with it the world.
  emit(client, 'Page.frameNavigated', { frame: { id: 'frame-1' } });
  assert.equal(await client.evaluateInHelperWorld('4'), 11);
});

test('a new target attachment gets its own helper world', async () => {
  const { client } = attachedClient(worldResponder());
  assert.equal(await client.evaluateInHelperWorld('1'), 10);
  client.sessionId = 'session-2';
  assert.equal(await client.evaluateInHelperWorld('1'), 11);
});

test('helper evaluation recreates a world whose document went away', async () => {
  const respond = worldResponder();
  let failNext = false;
  const { client } = attachedClient((method, params) => {
    if (method === 'Runtime.evaluate' && failNext) {
      failNext = false;
      throw new Error('CDP Runtime.evaluate failed: Cannot find context with specified id (code -32000)');
    }
    return respond(method, params);
  });
  assert.equal(await client.evaluateInHelperWorld('1'), 10);
  failNext = true;
  assert.equal(await client.evaluateInHelperWorld('2'), 11);
});

test('helper evaluation does not retry other failures', async () => {
  const respond = worldResponder();
  const { client, commands } = attachedClient((method, params) => {
    if (method === 'Runtime.evaluate') throw new Error('CDP Runtime.evaluate failed: boom (code -32000)');
    return respond(method, params);
  });
  await assert.rejects(client.evaluateInHelperWorld('1'), /boom/);
  assert.equal(commands.filter((command) => command.method === 'Runtime.evaluate').length, 1);
});
