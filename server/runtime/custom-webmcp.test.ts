import assert from 'node:assert/strict';
import test from 'node:test';
import { existsSync, mkdtempSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import type { BrowserReplCdpClient } from './browser-cdp-client.ts';
import { CustomWebMCPRegistry, matchesURLPattern } from './custom-webmcp.ts';

test('matches URL patterns across top-level and nested frame URLs', () => {
  assert.equal(
    matchesURLPattern(
      'https://js.stripe.com/v3/checkout-inner-origin-frame-abc.html#state',
      'https://js.stripe.com/v3/checkout-inner-origin-frame-*',
    ),
    true,
  );
  assert.equal(
    matchesURLPattern(
      'https://assets.braintreegateway.com/web/3.120.0/html/hosted-fields-frame.html',
      'https://assets.braintreegateway.com/web/*',
    ),
    true,
  );
  assert.equal(
    matchesURLPattern(
      'https://example.com/v3/checkout-inner-origin-frame-abc.html',
      'https://js.stripe.com/v3/checkout-inner-origin-frame-*',
    ),
    false,
  );
});

test('supports wildcard schemes and host boundaries', () => {
  assert.equal(matchesURLPattern('https://pay.example.com/form', '*://*.example.com/*'), true);
  assert.equal(matchesURLPattern('http://example.com/form', '*://*.example.com/*'), true);
  assert.equal(matchesURLPattern('https://example.org/form', '*://*.example.com/*'), false);
  assert.equal(matchesURLPattern('https://evil.com/.example.com/form', '*://*.example.com/*'), false);
  assert.equal(matchesURLPattern('https://evil.com/form?next=.example.com/path', '*://*.example.com/*'), false);
  assert.equal(matchesURLPattern('chrome-extension://abc/.example.com/form', '*://*.example.com/*'), false);
});

test('an empty registry leaves open pages untouched', async () => {
  const sent: string[] = [];
  const client = {
    async ensureConnected() {},
    async send(method: string) {
      sent.push(method);
      return {};
    },
    async listTargets() {
      return [{ targetId: 'page-1', type: 'page', title: '', url: 'https://example.com/', attached: false }];
    },
    subscribeEvents: () => () => {},
    subscribeDisconnect: () => () => {},
  };
  const registry = new CustomWebMCPRegistry(
    client as unknown as BrowserReplCdpClient,
    (_signal, callback) => callback(),
    () => {},
  );
  await (registry as any).reconcile();
  await registry.dispose();
  assert.deepEqual(sent, ['Target.setDiscoverTargets']);
});

test('a dirty marker from an earlier process sweeps pages until cleanup succeeds', async () => {
  const marker = join(mkdtempSync(join(tmpdir(), 'custom-webmcp-')), 'dirty');
  writeFileSync(marker, '');
  const sent: string[] = [];
  let failDispose = true;
  const client = {
    async ensureConnected() {},
    async send(method: string, params?: any) {
      sent.push(method);
      if (method === 'Target.attachToTarget') return { sessionId: 'session-1' };
      if (method === 'Page.getFrameTree') return { frameTree: { frame: { id: 'frame-1', loaderId: 'l', url: 'https://example.com/' } } };
      if (method === 'Page.createIsolatedWorld') return { executionContextId: 7 };
      if (method === 'Runtime.evaluate' && String(params?.expression).includes('delete globalThis')) {
        if (failDispose) throw new Error('timed out');
        return {};
      }
      if (method === 'Runtime.evaluate') return { result: { value: [] } };
      return {};
    },
    async listTargets() {
      return [{ targetId: 'page-1', type: 'page', title: '', url: 'https://example.com/', attached: false }];
    },
    subscribeEvents: () => () => {},
    subscribeDisconnect: () => () => {},
  };
  const registry = new CustomWebMCPRegistry(
    client as unknown as BrowserReplCdpClient,
    (_signal, callback) => callback(),
    () => {},
    marker,
  );
  await (registry as any).reconcile();
  assert.ok(sent.includes('Target.attachToTarget'));
  assert.ok(existsSync(marker), 'a failed cleanup keeps the marker');

  sent.length = 0;
  failDispose = false;
  await (registry as any).reconcile();
  assert.ok(sent.includes('Target.attachToTarget'), 'the retry sweeps the page again');
  assert.ok(!existsSync(marker), 'a successful cleanup clears the marker');
  await registry.dispose();
});

function recoveryClient(options: { failAttachOnce?: boolean; failWorldOnce?: boolean } = {}) {
  const sent: string[] = [];
  const subscribers: Array<(event: any) => void> = [];
  const emit = (method: string, params: unknown) => {
    for (const subscriber of subscribers) subscriber({ method, params, time: Date.now() });
  };
  let failAttach = options.failAttachOnce ?? false;
  let failWorld = options.failWorldOnce ?? false;
  const client = {
    async ensureConnected() {},
    async send(method: string) {
      sent.push(method);
      if (method === 'Target.detachFromTarget') {
        // Chromium reports a deliberate detach before answering it.
        emit('Target.detachedFromTarget', { sessionId: 'session-1' });
        return {};
      }
      if (method === 'Target.attachToTarget') {
        if (failAttach) {
          failAttach = false;
          throw new Error('attach failed');
        }
        return { sessionId: 'session-1' };
      }
      if (method === 'Page.getFrameTree') return { frameTree: { frame: { id: 'frame-1', loaderId: 'l', url: 'https://example.com/' } } };
      if (method === 'Page.createIsolatedWorld') {
        if (failWorld) {
          failWorld = false;
          throw new Error('timed out');
        }
        return { executionContextId: 7 };
      }
      if (method === 'Runtime.evaluate') return { result: { value: [] } };
      return {};
    },
    async listTargets() {
      return [{ targetId: 'page-1', type: 'page', title: '', url: 'https://example.com/', attached: false }];
    },
    subscribeEvents: (subscriber: (event: any) => void) => {
      subscribers.push(subscriber);
      return () => {};
    },
    subscribeDisconnect: () => () => {},
  };
  return { client: client as unknown as BrowserReplCdpClient, sent, emit };
}

function markedRegistry(client: BrowserReplCdpClient) {
  const marker = join(mkdtempSync(join(tmpdir(), 'custom-webmcp-')), 'dirty');
  writeFileSync(marker, '');
  const registry = new CustomWebMCPRegistry(client, (_signal, callback) => callback(), () => {}, marker);
  return { registry, marker };
}

test('a recovery sweep that could not attach to a page keeps the marker', async () => {
  const { client, sent } = recoveryClient({ failAttachOnce: true });
  const { registry, marker } = markedRegistry(client);
  await (registry as any).reconcile();
  assert.ok(existsSync(marker), 'an unattached page keeps the marker');
  sent.length = 0;
  await (registry as any).reconcile();
  assert.ok(sent.includes('Target.attachToTarget'), 'the retry attaches to the page');
  assert.ok(!existsSync(marker));
  await registry.dispose();
});

test('a graceful dispose after a complete sweep clears the marker', async () => {
  const { client } = recoveryClient();
  const { registry, marker } = markedRegistry(client);
  await registry.add({
    namespace: 'probe',
    tools: [{
      kind: 'page',
      match: { url_patterns: ['https://example.com/*'] },
      tool: { name: 'title', description: 'Read the title', inputSchema: { type: 'object', properties: {} } },
      execute: () => 'title',
    }],
  } as any);
  assert.ok(existsSync(marker));
  await registry.dispose();
  assert.ok(!existsSync(marker));
});

test('a dispose before any sweep keeps a marker from an earlier process', async () => {
  const { client } = recoveryClient();
  const { registry, marker } = markedRegistry(client);
  await registry.dispose();
  assert.ok(existsSync(marker));
});

test('a recovery sweep that could not create the isolated world keeps the marker', async () => {
  const { client, sent } = recoveryClient({ failWorldOnce: true });
  const { registry, marker } = markedRegistry(client);
  await (registry as any).reconcile();
  assert.ok(existsSync(marker), 'a page without its isolated world keeps the marker');
  sent.length = 0;
  await (registry as any).reconcile();
  assert.ok(sent.includes('Page.createIsolatedWorld'), 'the retry creates the world');
  assert.ok(!existsSync(marker));
  await registry.dispose();
});

test('a dispose after a page record was dropped keeps the marker', async () => {
  const { client, emit } = recoveryClient();
  const { registry, marker } = markedRegistry(client);
  await registry.add({
    namespace: 'probe',
    tools: [{
      kind: 'page',
      match: { url_patterns: ['https://example.com/*'] },
      tool: { name: 'title', description: 'Read the title', inputSchema: { type: 'object', properties: {} } },
      execute: () => 'title',
    }],
  } as any);
  emit('Target.detachedFromTarget', { sessionId: 'session-1' });
  await registry.dispose();
  assert.ok(existsSync(marker));
});
