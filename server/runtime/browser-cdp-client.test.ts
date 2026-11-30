import assert from 'node:assert/strict';
import test from 'node:test';

import { BrowserReplCdpClient } from './browser-cdp-client.ts';
import { BrowserHelpers } from './browser-helpers.ts';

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

// Each created world N has global object `global-N` and holds the marker
// most recently injected into the named world; evaluating in the helper world
// returns the number of the world the function ran on.
function worldResponder() {
  let nextContextId = 10;
  let marker = '';
  return (method: string, params: any) => {
    if (method === 'Page.addScriptToEvaluateOnNewDocument') {
      marker = JSON.parse(String(params.source).match(/globalThis, ("[^"]+")/)![1]);
      return { identifier: 'script-1' };
    }
    if (method === 'Page.getFrameTree') return { frameTree: { frame: { id: 'frame-1' } } };
    if (method === 'Page.createIsolatedWorld') return { executionContextId: nextContextId++ };
    if (method === 'Runtime.evaluate' && String(params.expression).startsWith('(delete this[')) {
      const reached = String(params.expression).includes(JSON.stringify(marker));
      return { result: reached ? { type: 'object', objectId: `global-${params.contextId}` } : { type: 'undefined' } };
    }
    if (method === 'Runtime.callFunctionOn' && params.returnByValue) {
      return { result: { type: 'number', value: Number(String(params.objectId).slice('global-'.length)) } };
    }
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
    if (method === 'Runtime.callFunctionOn' && params.returnByValue && failNext) {
      failNext = false;
      throw new Error('CDP Runtime.callFunctionOn failed: Cannot find context with specified id (code -32000)');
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
    if (method === 'Runtime.callFunctionOn' && params.returnByValue) {
      throw new Error('CDP Runtime.callFunctionOn failed: boom (code -32000)');
    }
    return respond(method, params);
  });
  await assert.rejects(client.evaluateInHelperWorld('1'), /boom/);
  assert.equal(
    commands.filter((command) => command.method === 'Runtime.callFunctionOn' && command.params.returnByValue).length,
    1,
  );
});

test('helper code runs on the world\'s global object, never a numeric context ID', async () => {
  const { client, commands } = attachedClient(worldResponder());
  await client.evaluateInHelperWorld('document.title');
  const evaluation = commands.at(-1)!;
  assert.equal(evaluation.method, 'Runtime.callFunctionOn');
  assert.equal(evaluation.params.objectId, 'global-10');
  assert.equal(evaluation.params.contextId, undefined);
  assert.match(evaluation.params.functionDeclaration, /return \(document\.title/);
});

test('each helper world is marked by name before its context ID is used', async () => {
  const { client, commands } = attachedClient(worldResponder());
  const first = await client.helperWorldHandle();
  emit(client, 'Page.frameNavigated', { frame: { id: 'frame-1' } });
  const second = await client.helperWorldHandle();
  assert.notEqual(first.marker, second.marker);
  const injections = commands.filter((command) => command.method === 'Page.addScriptToEvaluateOnNewDocument');
  assert.deepEqual(injections.map((command) => [command.params.worldName, command.params.runImmediately]), [
    ['browser-repl-helpers', true], ['browser-repl-helpers', true],
  ]);
  assert.ok(injections[0].params.source.includes(JSON.stringify(first.marker)));
  assert.equal(commands.filter((command) => command.method === 'Page.removeScriptToEvaluateOnNewDocument').length, 2);
  const order = commands.slice(0, 5).map((command) => command.method);
  assert.deepEqual(order, [
    'Page.addScriptToEvaluateOnNewDocument', 'Page.removeScriptToEvaluateOnNewDocument',
    'Page.getFrameTree', 'Page.createIsolatedWorld', 'Runtime.evaluate',
  ]);
});

test('a context ID that reaches another world is rejected and set up again', async () => {
  const respond = worldResponder();
  let wrongWorld = true;
  const { client } = attachedClient((method, params) => {
    if (method === 'Runtime.evaluate' && wrongWorld) {
      // The numeric ID named a context without the marker.
      wrongWorld = false;
      return { result: { type: 'undefined' } };
    }
    return respond(method, params);
  });
  assert.equal(await client.evaluateInHelperWorld('1'), 11);
});

test('a world that goes away during setup is set up again once', async () => {
  const respond = worldResponder();
  let failures = 1;
  const { client } = attachedClient((method, params) => {
    if (method === 'Runtime.evaluate' && failures-- > 0) {
      throw new Error('CDP Runtime.evaluate failed: Cannot find context with specified id (code -32000)');
    }
    return respond(method, params);
  });
  assert.equal(await client.evaluateInHelperWorld('1'), 11);
});

test('setup is retried at most once', async () => {
  const { client, commands } = attachedClient((method, params) => {
    if (method === 'Runtime.evaluate') {
      throw new Error('CDP Runtime.evaluate failed: Cannot find context with specified id (code -32000)');
    }
    return worldResponder()(method, params);
  });
  await assert.rejects(client.evaluateInHelperWorld('1'), /Cannot find context/);
  assert.equal(commands.filter((command) => command.method === 'Page.createIsolatedWorld').length, 2);
});

test('backend-node helpers refuse to run outside the helper world and retry in a new one', async () => {
  const respond = worldResponder();
  let outsideWorld = true;
  const { client, commands } = attachedClient((method, params) => {
    if (method === 'DOM.resolveNode') return { object: { objectId: `node-in-${params.executionContextId}` } };
    if (method === 'Runtime.callFunctionOn' && String(params.objectId).startsWith('node-in-')) {
      if (outsideWorld) {
        // The guard found no marker: the node resolved into another context.
        outsideWorld = false;
        return { exceptionDetails: { exception: { description: 'Error: Cannot find context with specified id' } } };
      }
      return { result: { type: 'boolean', value: true } };
    }
    return respond(method, params);
  });
  const helpers = new BrowserHelpers(client);
  assert.equal(await helpers.waitForElement({ backendNodeId: 5 }, { state: 'attached', timeoutSec: 0 }), true);
  assert.deepEqual(
    commands.filter((command) => command.method === 'DOM.resolveNode').map((command) => command.params.executionContextId),
    [10, 11],
  );
  const guarded = commands.filter(
    (command) => command.method === 'Runtime.callFunctionOn' && String(command.params.objectId).startsWith('node-in-'),
  );
  const markers = commands
    .filter((command) => command.method === 'Page.addScriptToEvaluateOnNewDocument')
    .map((command) => JSON.parse(command.params.source.match(/globalThis, ("[^"]+")/)[1]));
  assert.ok(guarded[0].params.functionDeclaration.includes(`delete global[${JSON.stringify(markers[0])}]`));
  assert.ok(!guarded[0].params.functionDeclaration.includes('globalThis['));
  assert.ok(guarded[1].params.functionDeclaration.includes(JSON.stringify(markers[1])));
});

test('a marker lookup that threw is rejected even though it carries an object ID', async () => {
  const respond = worldResponder();
  let threw = false;
  const { client } = attachedClient((method, params) => {
    if (method === 'Runtime.evaluate' && !threw) {
      threw = true;
      // V8 wraps a thrown value as the result and also fills exceptionDetails.
      return {
        result: { type: 'object', subtype: 'error', objectId: 'thrown-error' },
        exceptionDetails: { text: 'Uncaught', exception: { objectId: 'thrown-error' } },
      };
    }
    return respond(method, params);
  });
  assert.equal(await client.evaluateInHelperWorld('1'), 11);
});

test('the marker check uses the real global object and delete', async () => {
  const { client, commands } = attachedClient(worldResponder());
  const world = await client.helperWorldHandle();
  const lookup = commands.find((command) => command.method === 'Runtime.evaluate')!;
  assert.equal(lookup.params.expression, `(delete this[${JSON.stringify(world.marker)}]) === false ? this : undefined`);
  assert.ok(!lookup.params.expression.includes('globalThis'));
});
