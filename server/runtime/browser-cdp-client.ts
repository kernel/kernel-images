import { randomUUID } from 'node:crypto';

export interface CdpEvent {
  method: string;
  params: unknown;
  sessionId?: string;
  time: number;
}

export interface CdpTarget {
  targetId: string;
  type: string;
  title: string;
  url: string;
  attached: boolean;
  parentFrameId?: string;
}

export interface PendingDialog {
  type: string;
  message: string;
  since: number;
}

interface PendingCommand {
  resolve: (value: unknown) => void;
  reject: (error: Error) => void;
  method: string;
  timer: ReturnType<typeof setTimeout>;
}

interface PendingEventWaiter {
  method: string;
  sessionId: string | undefined;
  predicate?: (event: CdpEvent) => boolean;
  accept: (event: CdpEvent) => void;
  reject: (error: Error) => void;
}

const EVENT_RING_CAPACITY = 500;
const CONNECT_TIMEOUT_MS = 10_000;
// Individual CDP commands must not hang forever: Chromium occasionally never
// answers a command (e.g. Input.dispatchMouseEvent mouseWheel on a
// non-scrollable page), and an unanswered command would otherwise wedge the
// serialized execution queue until the outer execution timeout kills the
// whole REPL.
const COMMAND_TIMEOUT_MS = 30_000;
// COMMAND_DEADLINE_MARGIN_MS is how far below the executing request's
// deadline a CDP command's effective timeout is clamped, leaving room for
// the error to unwind and the response to be written before the daemon's
// execution timer fires and destructively kills the REPL. A renderer frozen
// behind a modal JavaScript dialog never answers session-routed commands;
// without this clamp every such command burned a whole REPL per attempt.
const COMMAND_DEADLINE_MARGIN_MS = 500;
// ENABLE_DOMAINS_BUDGET_MS bounds the total time attach() spends enabling
// CDP domains, and ENABLE_DOMAIN_COMMAND_TIMEOUT_MS each individual enable.
// A frozen renderer never answers Page.enable, so without a budget attach
// alone could consume the entire execution deadline and the command the
// caller actually wanted (e.g. Page.handleJavaScriptDialog or Page.reload,
// both answered browser-side) would never be sent.
const ENABLE_DOMAINS_BUDGET_MS = 10_000;
const ENABLE_DOMAIN_COMMAND_TIMEOUT_MS = 5_000;
// DIALOG_DISMISS_TIMEOUT_MS bounds the best-effort dismissal of a dialog
// that was already open when the runtime attached.
const DIALOG_DISMISS_TIMEOUT_MS = 5_000;
// RECONNECT_RETRY_DELAY_MS gives a just-restarted Chromium (or the DevTools
// proxy in front of it) a beat before the single reconnect-and-retry of a
// command whose connection died before answering anything.
const RECONNECT_RETRY_DELAY_MS = 150;

// Only observational or idempotent setup commands may be replayed after a
// connection closes before their acknowledgement arrives. Mutations and
// Runtime.evaluate are exact-once: Chromium may have applied them already.
const SAFE_RETRY_METHODS = new Set([
  'Accessibility.getFullAXTree',
  'Browser.getVersion',
  'DOM.enable',
  'DOM.getBoxModel',
  'DOM.getContentQuads',
  'DOM.getDocument',
  'DOM.querySelector',
  'DOM.querySelectorAll',
  'DOM.resolveNode',
  'Network.enable',
  'Page.captureScreenshot',
  'Page.createIsolatedWorld',
  'Page.enable',
  'Page.getFrameTree',
  'Page.getLayoutMetrics',
  'Runtime.enable',
  'SystemInfo.getInfo',
  'Target.getTargets',
]);

const HELPER_WORLD_NAME = 'browser-repl-helpers';

export interface HelperWorld {
  contextId: number;
  // Handle to the world's global object; stale handles fail rather than
  // reaching another process's context.
  globalObjectId: string;
  // Name of a global defined only in this world.
  marker: string;
}

// Errors meaning a command never ran because the helper world it named no
// longer exists, or a node resolved into another world.
function isMissingContextError(err: unknown): boolean {
  return /Cannot find context with specified id|Cannot find default execution context|Could not find object with given id|Argument should belong to the same JavaScript world/.test(
    String((err as any)?.message ?? err),
  );
}

export class CdpCommandTimeoutError extends Error {
  readonly cdpCommandTimeout = true;
}

export function isCdpCommandTimeout(err: unknown): boolean {
  return err instanceof CdpCommandTimeoutError || (err as any)?.cdpCommandTimeout === true;
}

export class CdpOutcomeUnknownError extends Error {
  readonly outcomeUnknown = true;

  constructor(method: string, cause: unknown) {
    super(
      `CDP ${method} outcome is unknown because the connection closed before its response; ` +
        'the command was not retried',
      { cause },
    );
  }
}

const INTERNAL_URL_PREFIXES = [
  'chrome://',
  'chrome-extension://',
  'chrome-untrusted://',
  'devtools://',
  'edge://',
  'about:',
];

export function isInternalUrl(url: string): boolean {
  return INTERNAL_URL_PREFIXES.some((p) => url.startsWith(p));
}

// The Browser REPL owns this connection so JavaScript cells can issue raw CDP
// commands and consume events without crossing another RPC boundary. It still
// connects through the Go DevTools proxy, which enforces policy and observes
// control commands. Go's telemetry and WebMCP clients intentionally use separate
// Chromium connections because CDP session IDs, target attachments, enabled
// domains, and event subscriptions are connection-scoped.
export class BrowserReplCdpClient {
  private readonly endpoint: string;
  private ws: WebSocket | null = null;
  private connecting: Promise<void> | null = null;
  private nextId = 1;
  private pending = new Map<number, PendingCommand>();
  private events: CdpEvent[] = [];
  private eventWaiters = new Set<PendingEventWaiter>();
  private eventSubscribers = new Set<(event: CdpEvent) => void>();
  private disconnectSubscribers = new Set<() => void>();

  sessionId: string | null = null;
  targetId: string | null = null;

  // Modal JavaScript dialogs need explicit state because they can freeze
  // renderer-routed commands while their Page.javascriptDialogOpening/Closed
  // events still arrive. pageInfo() uses pendingDialog to report the blocker
  // without evaluating in the frozen renderer. On a fresh target attachment,
  // an unresponsive renderer can mean a dialog was left open by an earlier
  // REPL process; attach() accepts that stale dialog to restore the target,
  // and onDialogAutoDismissed lets the REPL report that otherwise-surprising
  // automatic side effect instead of performing it silently.
  pendingDialog: PendingDialog | null = null;
  onDialogAutoDismissed?: (dialog: PendingDialog) => void;
  private rendererResponsive = true;

  executionDeadlineMs: number | null = null;

  private inFlightRequests = new Set<string>();
  private lastNetworkActivity = 0;

  // The isolated world helper code runs in on the attached target's main
  // frame, identified by a handle to its global object. Context IDs are
  // numbered per renderer process, so after a cross-process navigation a
  // cached ID can name another context; object IDs include the isolate, so a
  // stale handle fails instead. The world is valid for one document and is
  // dropped when the main frame navigates to another.
  private helperWorld: ({ sessionId: string } & HelperWorld) | null = null;

  constructor(endpoint: string) {
    this.endpoint = endpoint;
  }

  get connected(): boolean {
    return this.ws !== null && this.ws.readyState === WebSocket.OPEN;
  }

  private async resolveBrowserWsUrl(): Promise<string> {
    let parsed: URL;
    try {
      parsed = new URL(this.endpoint);
    } catch {
      return this.endpoint;
    }
    if (parsed.pathname && parsed.pathname !== '/') {
      return this.endpoint;
    }
    const httpBase = `${parsed.protocol === 'wss:' ? 'https' : 'http'}://${parsed.host}`;
    try {
      const res = await fetch(`${httpBase}/json/version`);
      if (res.ok) {
        const info = (await res.json()) as { webSocketDebuggerUrl?: string };
        if (info.webSocketDebuggerUrl) {
          return info.webSocketDebuggerUrl;
        }
      }
    } catch {
      // Fall through to the raw endpoint.
    }
    return this.endpoint;
  }

  async ensureConnected(): Promise<void> {
    if (this.connected) return;
    if (this.connecting) return this.connecting;

    this.connecting = (async () => {
      const url = await this.resolveBrowserWsUrl();
      await this.openSocket(url);
    })();

    try {
      await this.connecting;
    } finally {
      this.connecting = null;
    }
  }

  private openSocket(url: string): Promise<void> {
    return new Promise<void>((resolve, reject) => {
      const ws = new WebSocket(url);
      const timer = setTimeout(() => {
        try {
          ws.close();
        } catch {
          // ignore
        }
        reject(new Error(`timed out connecting to CDP endpoint ${this.endpoint}`));
      }, CONNECT_TIMEOUT_MS);

      ws.addEventListener('open', () => {
        clearTimeout(timer);
        this.ws = ws;
        resolve();
      });
      ws.addEventListener('error', () => {
        clearTimeout(timer);
        reject(new Error(`failed to connect to CDP endpoint ${this.endpoint}`));
      });
      ws.addEventListener('message', (event) => {
        this.onMessage(event.data);
      });
      ws.addEventListener('close', () => {
        this.onClose(ws);
      });
    });
  }

  private onClose(closed: WebSocket): void {
    if (this.ws !== closed) return;
    this.ws = null;
    this.sessionId = null;
    this.targetId = null;
    this.pendingDialog = null;
    this.rendererResponsive = true;
    this.inFlightRequests.clear();
    const err = new Error('CDP connection closed before the command response arrived');
    (err as any).connectionClosedBeforeResponse = true;
    for (const [, p] of this.pending) {
      clearTimeout(p.timer);
      p.reject(err);
    }
    this.pending.clear();
    for (const waiter of [...this.eventWaiters]) waiter.reject(err);
    for (const subscriber of this.disconnectSubscribers) subscriber();
  }

  private onMessage(data: unknown): void {
    if (typeof data !== 'string') return;
    let msg: any;
    try {
      msg = JSON.parse(data);
    } catch {
      return;
    }

    if (typeof msg.id === 'number') {
      const p = this.pending.get(msg.id);
      if (!p) return;
      this.pending.delete(msg.id);
      clearTimeout(p.timer);
      if (msg.error) {
        p.reject(new Error(`CDP ${p.method} failed: ${msg.error.message} (code ${msg.error.code})`));
      } else {
        p.resolve(msg.result);
      }
      return;
    }

    if (typeof msg.method === 'string') {
      this.onEvent(msg.method, msg.params, msg.sessionId);
    }
  }

  private onEvent(method: string, params: any, sessionId?: string): void {
    const event: CdpEvent = { method, params, sessionId, time: Date.now() };
    this.events.push(event);
    if (this.events.length > EVENT_RING_CAPACITY) {
      this.events.splice(0, this.events.length - EVENT_RING_CAPACITY);
    }

    if (sessionId && sessionId === this.sessionId) {
      if (method === 'Page.javascriptDialogOpening') {
        this.pendingDialog = {
          type: params?.type ?? 'alert',
          message: params?.message ?? '',
          since: Date.now(),
        };
      } else if (method === 'Page.javascriptDialogClosed') {
        this.pendingDialog = null;
      }
    }

    if (method.startsWith('Network.') && sessionId === this.sessionId) {
      this.lastNetworkActivity = Date.now();
      const requestId = params?.requestId;
      if (method === 'Network.requestWillBeSent' && requestId) {
        this.inFlightRequests.add(requestId);
      } else if (
        (method === 'Network.loadingFinished' || method === 'Network.loadingFailed') &&
        requestId
      ) {
        this.inFlightRequests.delete(requestId);
      }
    }

    if (
      method === 'Page.frameNavigated' &&
      sessionId !== undefined &&
      sessionId === this.helperWorld?.sessionId &&
      !params?.frame?.parentId
    ) {
      this.helperWorld = null;
    }

    if (method === 'Target.detachedFromTarget') {
      if (params?.sessionId && params.sessionId === this.sessionId) {
        this.sessionId = null;
        this.targetId = null;
        this.pendingDialog = null;
      }
    }

    for (const waiter of [...this.eventWaiters]) {
      if (waiter.method !== method || waiter.sessionId !== sessionId) continue;
      try {
        if (!waiter.predicate || waiter.predicate(event)) waiter.accept(event);
      } catch (err) {
        waiter.reject(err instanceof Error ? err : new Error(String(err)));
      }
    }
    for (const subscriber of this.eventSubscribers) subscriber(event);
  }

  subscribeEvents(subscriber: (event: CdpEvent) => void): () => void {
    this.eventSubscribers.add(subscriber);
    return () => this.eventSubscribers.delete(subscriber);
  }

  subscribeDisconnect(subscriber: () => void): () => void {
    this.disconnectSubscribers.add(subscriber);
    return () => this.disconnectSubscribers.delete(subscriber);
  }

  waitForEvent(
    method: string,
    options: {
      sessionId?: string;
      timeoutMs?: number;
      predicate?: (event: CdpEvent) => boolean;
    } = {},
  ): Promise<CdpEvent | null> {
    const { timeout } = this.effectiveCommandTimeout(options.timeoutMs);
    if (timeout <= 0) return Promise.resolve(null);

    return new Promise<CdpEvent | null>((resolve, reject) => {
      let settled = false;
      const finish = (error?: Error, event?: CdpEvent | null) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        this.eventWaiters.delete(waiter);
        if (error) reject(error);
        else resolve(event ?? null);
      };
      const waiter: PendingEventWaiter = {
        method,
        sessionId: options.sessionId,
        predicate: options.predicate,
        accept: (event) => finish(undefined, event),
        reject: (error) => finish(error),
      };
      const timer = setTimeout(() => finish(undefined, null), timeout);
      if (typeof timer.unref === 'function') timer.unref();
      this.eventWaiters.add(waiter);
      void this.ensureConnected().catch((err) =>
        finish(err instanceof Error ? err : new Error(String(err))),
      );
    });
  }

  async browserCommand<T = any>(method: string, params?: unknown): Promise<T> {
    return this.send<T>(method, params, undefined);
  }

  async sessionCommand<T = any>(method: string, params?: unknown, timeoutMs?: number): Promise<T> {
    try {
      return await this.sessionCommandOnce<T>(method, params, timeoutMs);
    } catch (err: any) {
      if (!err?.connectionClosedBeforeResponse) {
        throw err;
      }
      if (!SAFE_RETRY_METHODS.has(method)) {
        throw new CdpOutcomeUnknownError(method, err);
      }
      // The attached session died with the connection. Re-attach and replay
      // only commands whose effects are observational or idempotent.
      return this.sessionCommandOnce<T>(method, params, timeoutMs);
    }
  }

  private async sessionCommandOnce<T = any>(method: string, params?: unknown, timeoutMs?: number): Promise<T> {
    await this.ensureAttached();
    if (!this.rendererResponsive) {
      // The previous attach hit a frozen renderer (e.g. a dialog left open
      // by a previous REPL). Retry the domain enables: once the renderer
      // unfreezes (dialog dismissed, page reloaded) the session recovers
      // without a reattach.
      this.rendererResponsive = await this.enableDomains(this.sessionId!);
    }
    return this.send<T>(method, params, this.sessionId!, timeoutMs);
  }

  async send<T = any>(method: string, params?: unknown, sessionId?: string, timeoutMs?: number): Promise<T> {
    try {
      return await this.sendOnce<T>(method, params, sessionId, timeoutMs);
    } catch (err: any) {
      // Session-routed commands belong to the dead connection's session;
      // their retry (with re-attach) is sessionCommand's job. Foreign
      // sessions (evaluateOnTarget) surface the error unchanged.
      if (sessionId !== undefined || !err?.connectionClosedBeforeResponse) {
        throw err;
      }
      if (!SAFE_RETRY_METHODS.has(method)) {
        throw new CdpOutcomeUnknownError(method, err);
      }
      await new Promise((resolve) => setTimeout(resolve, RECONNECT_RETRY_DELAY_MS));
      return this.sendOnce<T>(method, params, sessionId, timeoutMs);
    }
  }

  private async sendOnce<T = any>(method: string, params?: unknown, sessionId?: string, timeoutMs?: number): Promise<T> {
    await this.ensureConnected();
    const id = this.nextId++;
    const payload: Record<string, unknown> = { id, method };
    if (params !== undefined) payload.params = params;
    if (sessionId) payload.sessionId = sessionId;

    const { timeout, clampedByDeadline } = this.effectiveCommandTimeout(timeoutMs);
    const rendererHint =
      sessionId && !this.rendererResponsive
        ? ' (the page renderer is unresponsive — a modal JavaScript dialog may be blocking it; ' +
          'recover with cdp("Page.handleJavaScriptDialog", { accept: true }) or cdp("Page.reload"))'
        : '';
    if (timeout <= 0) {
      throw new CdpCommandTimeoutError(
        `CDP ${method} could not run: the execution deadline has already been reached${rendererHint}`,
      );
    }

    return new Promise<T>((resolve, reject) => {
      const timer = setTimeout(() => {
        if (this.pending.delete(id)) {
          let message = `CDP ${method} timed out after ${timeout}ms`;
          if (clampedByDeadline) {
            message += ' (bounded by the execution timeout)';
          }
          message += rendererHint;
          const error = new CdpCommandTimeoutError(message);
          if (!SAFE_RETRY_METHODS.has(method)) {
            error.message += ' (outcome unknown; command was not retried)';
            (error as any).outcomeUnknown = true;
          }
          reject(error);
        }
      }, timeout);
      if (typeof timer.unref === 'function') timer.unref();
      this.pending.set(id, { resolve: resolve as (v: unknown) => void, reject, method, timer });
      try {
        this.ws!.send(JSON.stringify(payload));
      } catch (err: any) {
        clearTimeout(timer);
        this.pending.delete(id);
        const sendErr = new Error(`failed to send CDP ${method}: ${err?.message ?? err}`);
        (sendErr as any).connectionClosedBeforeResponse = true;
        reject(sendErr);
      }
    });
  }

  private effectiveCommandTimeout(overrideMs?: number): { timeout: number; clampedByDeadline: boolean } {
    let timeout = overrideMs ?? COMMAND_TIMEOUT_MS;
    const exec = this.executionDeadlineMs;
    if (exec !== null) {
      const remaining = exec - COMMAND_DEADLINE_MARGIN_MS - Date.now();
      if (remaining < timeout) {
        return { timeout: remaining, clampedByDeadline: true };
      }
    }
    return { timeout, clampedByDeadline: false };
  }

  async listTargets(timeoutMs?: number): Promise<CdpTarget[]> {
    await this.ensureConnected();
    const res = await this.send<{targetInfos: any[]}>('Target.getTargets', undefined, undefined, timeoutMs);
    return (res.targetInfos ?? []).map((t) => ({
      targetId: t.targetId,
      type: t.type,
      title: t.title ?? '',
      url: t.url ?? '',
      attached: !!t.attached,
      parentFrameId: t.parentFrameId,
    }));
  }

  async attach(targetId: string, {activate = true}: {activate?: boolean} = {}): Promise<string> {
    await this.ensureConnected();
    if (this.targetId === targetId && this.sessionId) {
      return this.sessionId;
    }
    const previousSessionId = this.sessionId;
    const res = await this.browserCommand<{ sessionId: string }>('Target.attachToTarget', {
      targetId,
      flatten: true,
    });
    this.sessionId = res.sessionId;
    this.targetId = targetId;
    this.pendingDialog = null;
    this.inFlightRequests.clear();
    this.lastNetworkActivity = Date.now();
    // Ordinary attachments make the target foreground. In headless Chromium a
    // hidden tab's JavaScript dialogs are auto-cancelled
    // (Page.javascriptDialogClosed with result:false fires immediately
    // after opening), which breaks the documented dialog semantics — and
    // which tab is active after a Chromium restart is not deterministic.
    // Best-effort: activation can be rejected for some target types.
    if (activate) {
      try {
        await this.browserCommand('Target.activateTarget', { targetId });
      } catch {
        // Ignore: dialog semantics degrade to Chromium's default for the tab.
      }
    }
    this.rendererResponsive = await this.enableDomains(this.sessionId);
    await this.dismissStaleDialog();
    if (previousSessionId && previousSessionId !== this.sessionId) {
      try {
        await this.browserCommand('Target.detachFromTarget', { sessionId: previousSessionId });
      } catch {
        // Best effort. A connection failure already invalidated both sessions;
        // other detach failures must not discard the newly attached target.
      }
    }
    return this.sessionId;
  }

  async detach(): Promise<void> {
    const sessionId = this.sessionId;
    if (!sessionId) return;
    await this.browserCommand('Target.detachFromTarget', { sessionId });
    this.sessionId = null;
    this.targetId = null;
    this.pendingDialog = null;
    this.inFlightRequests.clear();
  }

  private async enableDomains(sessionId: string): Promise<boolean> {
    const start = Date.now();
    // Runtime.enable is deliberately absent: with the Runtime domain enabled,
    // Chromium previews every console argument for the client, and pages can
    // observe that preview through property getters. Evaluation does not need
    // it, and helper code gets its execution context from
    // Page.createIsolatedWorld instead of Runtime.executionContextCreated.
    for (const method of ['Page.enable', 'DOM.enable', 'Network.enable']) {
      const remaining = ENABLE_DOMAINS_BUDGET_MS - (Date.now() - start);
      if (remaining <= 0) {
        return false;
      }
      try {
        await this.send(method, undefined, sessionId, Math.min(remaining, ENABLE_DOMAIN_COMMAND_TIMEOUT_MS));
      } catch (err) {
        if (isCdpCommandTimeout(err)) {
          return false;
        }
        // Domain unsupported on this target; ignore.
      }
    }
    return true;
  }

  private async dismissStaleDialog(): Promise<void> {
    if (!this.sessionId) return;
    if (this.rendererResponsive && !this.pendingDialog) return;
    let dismissed: PendingDialog | null = null;
    try {
      await this.send(
        'Page.handleJavaScriptDialog',
        { accept: true },
        this.sessionId,
        DIALOG_DISMISS_TIMEOUT_MS,
      );
      dismissed = this.pendingDialog ?? { type: 'unknown', message: '', since: Date.now() };
    } catch {
      // No dialog is showing (or the command could not be answered in
      // time). Leave pendingDialog untouched so pageInfo still reports a
      // detected dialog and the caller can retry the dismissal explicitly.
    }
    if (dismissed) {
      this.pendingDialog = null;
      this.onDialogAutoDismissed?.(dismissed);
      if (!this.rendererResponsive) {
        // The dismissed dialog may have been what froze the renderer.
        this.rendererResponsive = await this.enableDomains(this.sessionId);
      }
    }
  }

  async ensureAttached(): Promise<void> {
    await this.ensureConnected();
    if (this.sessionId && this.targetId) {
      return;
    }
    // A target can be destroyed between listing and attaching (target swap
    // during navigation); re-list and retry once instead of surfacing the
    // raw CDP error to the caller.
    for (let attempt = 0; attempt < 2; attempt++) {
      const targets = await this.listTargets();
      const pages = targets.filter((t) => t.type === 'page');
      const pick =
        pages.find((t) => t.targetId === this.targetId) ??
        pages.find((t) => !isInternalUrl(t.url)) ??
        pages[0];
      if (!pick) {
        break;
      }
      try {
        await this.attach(pick.targetId);
        return;
      } catch (err: any) {
        if (attempt === 0 && String(err?.message ?? err).includes('No target with given id found')) {
          continue;
        }
        throw err;
      }
    }
    const created = await this.browserCommand<{ targetId: string }>('Target.createTarget', {
      url: 'about:blank',
    });
    await this.attach(created.targetId);
  }

  async waitForNavigationCommit(
    targetId: string,
    navigation: { frameId?: string; loaderId?: string },
    expectedUrl: string,
    timeoutMs: number,
  ): Promise<void> {
    if (this.targetId !== targetId || !this.sessionId) {
      throw new Error(`cannot wait for navigation: target ${targetId} is not attached`);
    }
    const deadline = Date.now() + timeoutMs;
    for (;;) {
      try {
        const { frameTree } = await this.send<any>('Page.getFrameTree', undefined, this.sessionId, 1_000);
        const frame = frameTree?.frame;
        if (
          frame?.id === navigation.frameId &&
          (navigation.loaderId ? frame.loaderId === navigation.loaderId : frame.url === expectedUrl)
        ) {
          return;
        }
      } catch {
        // Renderer busy or target gone; keep polling until the deadline so
        // newTab reports one consistent commit-timeout error.
      }
      if (Date.now() >= deadline) {
        throw new Error(`navigation to ${JSON.stringify(expectedUrl)} did not commit within ${timeoutMs}ms`);
      }
      await new Promise((resolve) => setTimeout(resolve, 50));
    }
  }

  async waitForTargetGone(targetId: string, timeoutMs: number): Promise<void> {
    const deadline = Date.now() + timeoutMs;
    for (;;) {
      try {
        const targets = await this.listTargets();
        if (!targets.some((t) => t.targetId === targetId)) {
          return;
        }
      } catch {
        return;
      }
      if (Date.now() > deadline) {
        return;
      }
      await new Promise((resolve) => setTimeout(resolve, 50));
    }
  }

  async ensureRealTab(): Promise<CdpTarget> {
    await this.ensureAttached();
    const targets = await this.listTargets();
    const current = targets.find((t) => t.targetId === this.targetId);
    if (current && current.type === 'page' && !isInternalUrl(current.url)) {
      return current;
    }
    const real = targets.find((t) => t.type === 'page' && !isInternalUrl(t.url));
    if (real) {
      await this.attach(real.targetId);
      return real;
    }
    const created = await this.browserCommand<{ targetId: string }>('Target.createTarget', {
      url: 'about:blank',
    });
    await this.attach(created.targetId);
    const after = await this.listTargets();
    return (
      after.find((t) => t.targetId === created.targetId) ?? {
        targetId: created.targetId,
        type: 'page',
        title: '',
        url: 'about:blank',
        attached: true,
      }
    );
  }

  async evaluateOnTarget<T = any>(targetId: string, expression: string): Promise<T> {
    await this.ensureConnected();
    const res = await this.browserCommand<{ sessionId: string }>('Target.attachToTarget', {
      targetId,
      flatten: true,
    });
    const sessionId = res.sessionId;
    try {
      return await this.evaluate(sessionId, expression);
    } finally {
      try {
        await this.browserCommand('Target.detachFromTarget', { sessionId });
      } catch {
        // ignore
      }
    }
  }

  // Returns an execution context in an isolated world on the attached
  // target's main frame. The world shares the page's DOM but not its
  // JavaScript globals or prototypes, so page scripts can neither observe
  // helper code nor intercept the DOM methods it calls.
  async helperWorldHandle(): Promise<HelperWorld> {
    await this.ensureAttached();
    const sessionId = this.sessionId!;
    if (this.helperWorld?.sessionId === sessionId) return this.helperWorld;
    // Define a random marker global in the named world before its numeric
    // context ID is used, so the lookup below can confirm it reached this
    // world: after a cross-process navigation the ID may name another
    // context. The script is removed at once so later documents do not run it.
    const marker = `__${randomUUID().replace(/-/g, '')}`;
    const { identifier } = await this.sessionCommand<{ identifier: string }>('Page.addScriptToEvaluateOnNewDocument', {
      source: `Object.defineProperty(globalThis, ${JSON.stringify(marker)}, { value: true });`,
      worldName: HELPER_WORLD_NAME,
      runImmediately: true,
    });
    try {
      await this.sessionCommand('Page.removeScriptToEvaluateOnNewDocument', { identifier });
    } catch {
      // The script only matters for this document; a failed removal at worst
      // defines one more unused marker in a later document's helper world.
    }
    const { frameTree } = await this.sessionCommand<{ frameTree: { frame: { id: string } } }>('Page.getFrameTree');
    const { executionContextId } = await this.sessionCommand<{ executionContextId: number }>(
      'Page.createIsolatedWorld',
      { frameId: frameTree.frame.id, worldName: HELPER_WORLD_NAME, grantUniveralAccess: false },
    );
    // `this` at script top level is the real global object, which page code
    // cannot rebind the way it can `globalThis`. The marker is a
    // non-configurable own property, so deleting it fails only in the helper
    // world; `delete` is syntax, so page code cannot override it. Thrown
    // results carry an object ID too, so they are rejected first.
    const global = await this.sessionCommand<any>('Runtime.evaluate', {
      expression: `(delete this[${JSON.stringify(marker)}]) === false ? this : undefined`,
      contextId: executionContextId,
    });
    const globalObjectId = global.result?.objectId;
    if (global.exceptionDetails || global.result?.subtype === 'error' || typeof globalObjectId !== 'string') {
      throw new Error('helper world lookup did not reach the helper world (Cannot find context with specified id)');
    }
    const world = { contextId: executionContextId, globalObjectId, marker };
    if (this.sessionId === sessionId) this.helperWorld = { sessionId, ...world };
    return world;
  }

  // Runs fn with the helper world, setting the world up again once if it went
  // away, or a lookup reached another context, before a command ran. Those
  // errors mean no helper code ran, so the retry cannot repeat side effects.
  async withHelperWorld<T>(fn: (world: HelperWorld) => Promise<T>): Promise<T> {
    for (let attempt = 0; ; attempt++) {
      let world: HelperWorld | null = null;
      try {
        world = await this.helperWorldHandle();
        return await fn(world);
      } catch (err) {
        if (attempt > 0 || !isMissingContextError(err)) throw err;
        if (world && this.helperWorld?.globalObjectId === world.globalObjectId) this.helperWorld = null;
      }
    }
  }

  async evaluateInHelperWorld<T = any>(expression: string): Promise<T> {
    return this.withHelperWorld(async ({ globalObjectId }) => this.decodeEvaluation<T>(
      await this.sessionCommand<any>('Runtime.callFunctionOn', {
        objectId: globalObjectId,
        functionDeclaration: `function () { return (${expression}\n); }`,
        awaitPromise: true,
        returnByValue: true,
      }),
    ));
  }

  async evaluate<T = any>(sessionId: string, expression: string): Promise<T> {
    return this.decodeEvaluation<T>(await this.send<any>(
      'Runtime.evaluate',
      { expression, awaitPromise: true, returnByValue: true },
      sessionId,
    ));
  }

  private decodeEvaluation<T>(evalRes: any): T {
    if (evalRes.exceptionDetails || evalRes.result?.subtype === 'error') {
      const desc =
        evalRes.result?.description ??
        evalRes.exceptionDetails?.exception?.description ??
        evalRes.exceptionDetails?.text ??
        'evaluation failed';
      throw new Error(desc);
    }
    if ('value' in (evalRes.result ?? {})) {
      return evalRes.result.value as T;
    }
    return this.decodeUnserializable(evalRes.result?.unserializableValue) as T;
  }

  private decodeUnserializable(value: unknown): unknown {
    if (value === 'NaN') return Number.NaN;
    if (value === 'Infinity') return Number.POSITIVE_INFINITY;
    if (value === '-Infinity') return Number.NEGATIVE_INFINITY;
    if (value === '-0') return -0;
    if (typeof value === 'string' && /^-?\d+n$/.test(value)) return BigInt(value.slice(0, -1));
    return undefined;
  }

  drainEvents(): CdpEvent[] {
    const events = this.events;
    this.events = [];
    return events;
  }

  networkIdleState(): { inFlight: number; lastActivity: number } {
    return { inFlight: this.inFlightRequests.size, lastActivity: this.lastNetworkActivity };
  }

  close(): void {
    if (this.ws) {
      try {
        this.ws.close();
      } catch {
        // ignore
      }
    }
    this.onClose(this.ws as WebSocket);
    this.ws = null;
  }
}
