import { afterEach, beforeEach, describe, expect, test } from 'bun:test'
import { BaseClient, CONNECT_STAGE_TIMEOUT_MS, resolveConnectStageTimeoutMs } from '../src/neko/base'

const posted: Record<string, any>[] = []
const timers: { id: number; delay: number; run: () => void }[] = []
const realClearTimeout = globalThis.clearTimeout
let nextTimerId = 1

// The client mixes `window.setTimeout` with a bare `clearTimeout`, so the global
// has to be stubbed too for a cleared stage bound to actually be cancelled.
function clearTimer(id: number) {
  const index = timers.findIndex((timer) => timer.id === id)
  if (index !== -1) timers.splice(index, 1)
}

function runTimers(delay: number) {
  for (const timer of [...timers]) {
    if (timer.delay !== delay) continue
    clearTimer(timer.id)
    timer.run()
  }
}

let lastPeer: FakePeer | undefined

class FakePeer {
  iceConnectionState = 'new'
  connectionState = 'new'
  signalingState = 'stable'
  onconnectionstatechange: () => void = () => {}
  onsignalingstatechange: () => void = () => {}
  oniceconnectionstatechange: () => void = () => {}
  onicecandidate: (event: RTCPeerConnectionIceEvent) => void = () => {}
  onnegotiationneeded: () => void = () => {}
  ontrack: (event: RTCTrackEvent) => void = () => {}
  async setRemoteDescription() {}
  async setLocalDescription() {}
  async createAnswer() {
    return { sdp: 'v=0' }
  }
  async createOffer() {
    return { sdp: 'v=0' }
  }
  async addIceCandidate() {}
  createDataChannel() {
    return { onerror: () => {}, onmessage: () => {}, onclose: () => {}, close: () => {} }
  }
  close() {}
}

class FakeSocket {
  static OPEN = 1
  readyState = 0
  onopen: () => void = () => {}
  onmessage: (e: MessageEvent) => void = () => {}
  onerror: (e: Event) => void = () => {}
  onclose: (e: CloseEvent) => void = () => {}
  constructor(public url: string) {}
  send() {}
  close() {
    this.readyState = 3
  }
}

class TestClient extends BaseClient {
  reasons: (Error | undefined)[] = []
  connectEvents = 0
  protected RECONNECTING() {}
  protected CONNECTING() {}
  protected CONNECTED() {
    this.connectEvents += 1
  }
  protected DISCONNECTED(reason?: Error) {
    this.reasons.push(reason)
  }
  protected TRACK() {}
  protected DATA() {}

  provide() {
    return this['onMessage']({
      data: JSON.stringify({ event: 'signal/provide', id: 'x', lite: false, ice: [], sdp: 'v=0' }),
    } as MessageEvent)
  }

  offer() {
    return this['onMessage']({
      data: JSON.stringify({ event: 'signal/offer', sdp: 'v=0' }),
    } as MessageEvent)
  }

  connectPeer() {
    this['_peer']!.iceConnectionState = 'connected'
    this['_peer']!.oniceconnectionstatechange()
  }

  openSocket() {
    this['_ws']!.readyState = FakeSocket.OPEN
    this['_ws']!.onopen()
  }
}

function setPeerConstructor(impl: () => unknown) {
  const ctor = function () {
    lastPeer = (impl() ?? {}) as FakePeer
    return lastPeer
  } as unknown as typeof RTCPeerConnection
  ctor.prototype = { addTransceiver() {} }
  Object.defineProperty(globalThis, 'RTCPeerConnection', { value: ctor, configurable: true })
}

beforeEach(() => {
  posted.length = 0
  timers.length = 0
  lastPeer = undefined
  nextTimerId = 1
  const parent = { postMessage: (m: Record<string, any>) => posted.push(m) }
  Object.defineProperty(globalThis, 'window', {
    value: {
      parent,
      setTimeout: (run: () => void, delay: number) => {
        const id = nextTimerId++
        timers.push({ id, delay, run })
        return id
      },
      clearTimeout: clearTimer,
    },
    configurable: true,
  })
  globalThis.clearTimeout = clearTimer
  Object.defineProperty(globalThis, 'document', { value: { referrer: '' }, configurable: true })
  Object.defineProperty(globalThis, 'WebSocket', { value: FakeSocket, configurable: true })
  setPeerConstructor(() => new FakePeer())
})

afterEach(() => {
  globalThis.clearTimeout = realClearTimeout
  for (const key of ['window', 'document', 'WebSocket', 'RTCPeerConnection']) {
    Reflect.deleteProperty(globalThis, key)
  }
})

test('focus sync echoes the input request ID without treating cursor frames as replies', () => {
  const client = new TestClient()
  let sent: ArrayBuffer
  client['_channel'] = {
    readyState: 'open',
    send: (b: ArrayBuffer) => {
      sent = b
    },
  } as RTCDataChannel
  const replies: number[] = []
  client.on('focusSync', (id) => replies.push(id))
  client.syncFocus(0x12345678)
  expect([...new Uint8Array(sent!)]).toEqual([6, 4, 0, 0x78, 0x56, 0x34, 0x12])
  client['onData'](new MessageEvent('message', { data: new Uint8Array([1, 0, 7, 0, 0, 0, 0]).buffer }))
  client['onData'](new MessageEvent('message', { data: sent! }))
  expect(replies).toEqual([0x12345678])
})

describe('live view connect failures', () => {
  test('a throw from peer construction is reported with reason peer', async () => {
    setPeerConstructor(() => {
      throw new Error('RTCPeerConnection blocked')
    })

    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client.provide()

    expect(posted).toEqual([
      {
        type: 'KERNEL_CONNECTION_FAILED',
        reason: 'peer',
        iceConnectionState: 'disconnected',
        connectionState: undefined,
        signalingState: undefined,
        socketOpen: true,
      },
    ])
    expect(client.reasons.map((r) => r?.message)).toEqual(['RTCPeerConnection blocked'])
  })

  test('a socket that closes before any peer is established reports reason transport', () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client['_ws']!.readyState = FakeSocket.OPEN

    client['_ws']!.onclose({ code: 1005, reason: '' } as CloseEvent)

    expect(posted).toHaveLength(1)
    expect(posted[0].type).toBe('KERNEL_CONNECTION_FAILED')
    expect(posted[0].reason).toBe('transport')
  })

  test('an unsupported browser fails once and opens no socket', () => {
    Reflect.deleteProperty(globalThis, 'RTCPeerConnection')
    const client = new TestClient()

    client.connect('ws://host/ws', 'pw', 'kernel')
    client.connect('ws://host/ws', 'pw', 'kernel')

    expect(posted).toHaveLength(1)
    expect(posted[0].reason).toBe('unsupported')
    expect(client['_ws']).toBeUndefined()
  })

  test('a transport stage timeout reports one event, tagged with the stage', () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')

    expect(client['_stage']).toBe('transport')

    runTimers(CONNECT_STAGE_TIMEOUT_MS.transport)

    expect(posted.map((m) => m.type)).toEqual(['KERNEL_CONNECTION_TIMEOUT'])
    expect(posted[0].reason).toBe('transport')
  })

  test('the signaling stage starts when the socket opens and keeps its own reason', () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()

    expect(client['_stage']).toBe('signaling')

    runTimers(CONNECT_STAGE_TIMEOUT_MS.signaling)

    expect(posted.map((m) => m.type)).toEqual(['KERNEL_CONNECTION_TIMEOUT'])
    expect(posted[0].reason).toBe('signaling')
  })

  test('after signal/provide the media stage starts and reports its own reason', async () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client.provide()

    expect(client['_stage']).toBe('media')

    runTimers(CONNECT_STAGE_TIMEOUT_MS.media)

    expect(posted).toHaveLength(1)
    expect(posted[0].type).toBe('KERNEL_CONNECTION_TIMEOUT')
    expect(posted[0].reason).toBe('media')
  })

  test('ICE reaching checking leaves the media bound armed and reports it if it stalls', async () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client.provide()

    lastPeer!.iceConnectionState = 'checking'
    client['_peer']!.oniceconnectionstatechange()

    expect(client['_timeout']).toBeDefined()

    runTimers(CONNECT_STAGE_TIMEOUT_MS.media)

    expect(posted.map((m) => m.type)).toEqual(['KERNEL_CONNECTION_TIMEOUT'])
    expect(posted[0].reason).toBe('media')
  })

  test('ICE reaching connected clears the media bound', async () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client.provide()

    client.connectPeer()

    expect(client['_timeout']).toBeUndefined()

    runTimers(CONNECT_STAGE_TIMEOUT_MS.media)

    expect(posted).toEqual([])
  })

  test('ICE reaching completed from checking clears the media bound', async () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client.provide()

    lastPeer!.iceConnectionState = 'checking'
    client['_peer']!.oniceconnectionstatechange()
    lastPeer!.iceConnectionState = 'completed'
    client['_peer']!.oniceconnectionstatechange()

    expect(client['_timeout']).toBeUndefined()
    expect(client.connectEvents).toBe(1)

    runTimers(CONNECT_STAGE_TIMEOUT_MS.media)

    expect(posted).toEqual([])
  })

  test('a peer that reports connected and then completed is reported once', async () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client.provide()

    client.connectPeer()

    lastPeer!.iceConnectionState = 'completed'
    client['_peer']!.oniceconnectionstatechange()

    expect(client.connectEvents).toBe(1)
  })

  test('a stage timeout is not followed by a second event for the same connect', () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    runTimers(CONNECT_STAGE_TIMEOUT_MS.transport)

    client['onDisconnected'](new Error('late close'))

    expect(posted).toHaveLength(1)
  })

  test('the payload carries the connection state at the moment of failure', async () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client.provide()

    runTimers(CONNECT_STAGE_TIMEOUT_MS.media)

    expect(posted[0]).toEqual({
      type: 'KERNEL_CONNECTION_TIMEOUT',
      reason: 'media',
      iceConnectionState: 'new',
      connectionState: 'new',
      signalingState: 'stable',
      socketOpen: true,
    })
    expect('attempts' in posted[0]).toBe(false)
  })

  test('an untagged pre-connect disconnect falls back to reason peer', () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')

    client['onDisconnected'](new Error('peer failed'))

    expect(posted).toHaveLength(1)
    expect(posted[0].reason).toBe('peer')
  })

  test('a server-initiated disconnect before connecting keeps its own reason', () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')

    client['_failure'] = 'server'
    client['onDisconnected'](new Error('kicked'))

    expect(posted).toHaveLength(1)
    expect(posted[0].reason).toBe('server')
  })

  test('a disconnect after connecting is reported as a disconnect, not a connect failure', () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client['_ws']!.readyState = FakeSocket.OPEN
    client['_peer'] = {} as RTCPeerConnection
    client['_state'] = 'connected'
    client['onConnected']()

    client['onDisconnected'](new Error('network blip'))

    expect(posted).toEqual([])
    expect(client.reasons.map((r) => r?.message)).toEqual(['network blip'])
  })

  test('stops opening sockets once it has given up', () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client['_ws']!.readyState = FakeSocket.OPEN
    client['_ws']!.onclose({ code: 1005, reason: '' } as CloseEvent)

    const socket = client['_ws']
    client.connect('ws://host/ws', 'pw', 'kernel')

    expect(client['_ws']).toBeUndefined()
    expect(socket).toBeUndefined()
    expect(posted).toHaveLength(1)
  })

  test('a later signal/offer after connecting does not re-arm the media bound', async () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client.provide()

    lastPeer!.iceConnectionState = 'checking'
    client['_peer']!.oniceconnectionstatechange()
    client.connectPeer()

    await client.offer()

    expect(client['_timeout']).toBeUndefined()

    runTimers(CONNECT_STAGE_TIMEOUT_MS.media)

    expect(posted).toEqual([])
  })

  test('a renegotiation offer while connecting is still bounded', async () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client.provide()

    await client.offer()

    expect(client['_stage']).toBe('media')

    runTimers(CONNECT_STAGE_TIMEOUT_MS.media)

    expect(posted.map((m) => m.reason)).toEqual(['media'])
  })

  test('a socket that opens after a transport timeout opens no new bound', () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    const socket = client['_ws']!

    runTimers(CONNECT_STAGE_TIMEOUT_MS.transport)

    expect(posted.map((m) => m.type)).toEqual(['KERNEL_CONNECTION_TIMEOUT'])

    socket.readyState = FakeSocket.OPEN
    socket.onopen()

    runTimers(CONNECT_STAGE_TIMEOUT_MS.signaling)

    expect(posted).toHaveLength(1)
  })

  // The stages run in sequence, so their bounds are a budget: an embedder that
  // gives up before the last one expires never sees the reason for the stage that
  // stalled. These are the values the live-view docs quote, and the proxy can
  // override any of them per region, so a change here has to move the docs too.
  test('the shipped defaults are the bounds the live-view docs quote', () => {
    expect(CONNECT_STAGE_TIMEOUT_MS).toEqual({ transport: 15000, signaling: 3000, media: 30000 })
  })

  // The live-view proxy injects window.KERNEL_LIVE_VIEW_CONNECT_TIMEOUTS_MS
  // with the page, so a region can retune a stage without a browser image
  // release.
  describe('injected connect bounds', () => {
    test('a stage the override names is used, and unnamed stages keep their default', () => {
      expect(resolveConnectStageTimeoutMs({ media: 9000 })).toEqual({ ...CONNECT_STAGE_TIMEOUT_MS, media: 9000 })
    })

    test('values that are not a positive number of milliseconds are ignored', () => {
      const overrides = { transport: 0, signaling: -1, media: '5000' }

      expect(resolveConnectStageTimeoutMs(overrides)).toEqual(CONNECT_STAGE_TIMEOUT_MS)
    })

    test('a stage that is not a bound is ignored', () => {
      expect(resolveConnectStageTimeoutMs({ connect: 9000 })).toEqual(CONNECT_STAGE_TIMEOUT_MS)
    })

    test('no injected override leaves every stage at its default', () => {
      expect(resolveConnectStageTimeoutMs()).toEqual(CONNECT_STAGE_TIMEOUT_MS)
      expect(resolveConnectStageTimeoutMs(null)).toEqual(CONNECT_STAGE_TIMEOUT_MS)
      expect(resolveConnectStageTimeoutMs('30000')).toEqual(CONNECT_STAGE_TIMEOUT_MS)
    })
  })
})

// A client whose first connect succeeded, as a live view looks before a phone locks.
async function establishedClient() {
  const client = new TestClient()
  client.connect('ws://host/ws', 'pw', 'kernel')
  client.openSocket()
  await client.provide()
  client.connectPeer()
  return client
}

describe('live view dropped sessions', () => {
  test('a socket that closes after connecting is a recoverable drop, not a connect failure', async () => {
    const client = await establishedClient()

    client['_ws']!.onclose({ code: 1006, reason: '' } as CloseEvent)

    expect(posted).toEqual([])
    expect(client.reasons.map((r) => r?.message)).toEqual(['websocket closed'])
    expect(client.recoverable).toBe(true)
    expect(client['_ws']).toBeUndefined()
  })

  test('signal/close from the server drops the session while the socket is open', async () => {
    const client = await establishedClient()
    const socket = client['_ws']!

    await client['onMessage']({ data: JSON.stringify({ event: 'signal/close' }) } as MessageEvent)

    expect(socket.readyState).toBe(3)
    expect(client.reasons.map((r) => r?.message)).toEqual(['peer closed by server'])
    expect(client.recoverable).toBe(true)
    expect(posted).toEqual([])
  })

  test('a reconnect attempt that fails before connecting is retried, not reported', async () => {
    const client = await establishedClient()
    client['_ws']!.onclose({ code: 1006, reason: '' } as CloseEvent)

    client.connect('ws://host/ws', 'pw', 'kernel')
    client['_ws']!.onclose({ code: 1006, reason: '' } as CloseEvent)

    expect(posted).toEqual([])
    expect(client['_gaveUp']).toBe(false)
    expect(client.recoverable).toBe(true)
    client.connect('ws://host/ws', 'pw', 'kernel')
    expect(client['_ws']).toBeDefined()
  })

  test('a reconnect attempt that times out is retried, not reported', async () => {
    const client = await establishedClient()
    client['_ws']!.onclose({ code: 1006, reason: '' } as CloseEvent)

    client.connect('ws://host/ws', 'pw', 'kernel')
    runTimers(CONNECT_STAGE_TIMEOUT_MS.transport)

    expect(posted).toEqual([])
    expect(client['_gaveUp']).toBe(false)
    expect(client.reasons.map((r) => r?.message)).toEqual(['websocket closed', 'transport timeout'])
  })

  test('a reconnect attempt that succeeds reports connected again', async () => {
    const client = await establishedClient()
    client['_ws']!.onclose({ code: 1006, reason: '' } as CloseEvent)

    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client.provide()
    client.connectPeer()

    expect(client.connectEvents).toBe(2)
    expect(posted).toEqual([])
  })

  test('a close the proxy marks as session gone ends the session', async () => {
    const client = await establishedClient()

    client['_ws']!.onclose({ code: 4410, reason: 'session no longer exists' } as CloseEvent)

    expect(client.recoverable).toBe(false)
    expect(posted).toEqual([])
  })

  test('candidates buffered by a dropped attempt do not reach the next peer', async () => {
    const client = await establishedClient()
    client['_ws']!.onclose({ code: 1006, reason: '' } as CloseEvent)

    client.connect('ws://host/ws', 'pw', 'kernel')
    client.openSocket()
    await client['onMessage']({
      data: JSON.stringify({ event: 'signal/candidate', data: JSON.stringify({ candidate: 'stale' }) }),
    } as MessageEvent)
    expect(client['_candidates']).toHaveLength(1)
    client['_ws']!.onclose({ code: 1006, reason: '' } as CloseEvent)

    expect(client['_candidates']).toEqual([])
  })

  test('a disconnect the server sends ends the session', async () => {
    const client = await establishedClient()

    client['_failure'] = 'server'
    client['onDisconnected'](new Error('kicked'))

    expect(client.recoverable).toBe(false)
  })

  test('a connect that never succeeded is not recoverable', () => {
    const client = new TestClient()
    client.connect('ws://host/ws', 'pw', 'kernel')
    client['_ws']!.onclose({ code: 1006, reason: '' } as CloseEvent)

    expect(client.recoverable).toBe(false)
    expect(posted.map((m) => m.type)).toEqual(['KERNEL_CONNECTION_FAILED'])
  })
})

describe('live view stream liveness', () => {
  function withStats(client: TestClient, samples: number[]) {
    client['_peer']!.getStats = (async () => {
      const bytes = samples.shift() ?? 0
      return new Map([['in', { type: 'inbound-rtp', bytesReceived: bytes }]])
    }) as unknown as RTCPeerConnection['getStats']
  }

  async function check(client: TestClient) {
    const alive = client.streamAlive(2000)
    // let the first sample resolve and the wait start
    await Promise.resolve()
    await Promise.resolve()
    runTimers(2000)
    return alive
  }

  test('a stream that still receives bytes is alive', async () => {
    const client = await establishedClient()
    withStats(client, [1000, 5000])
    expect(await check(client)).toBe(true)
  })

  test('a stream that receives nothing is dead', async () => {
    const client = await establishedClient()
    withStats(client, [1000, 1000])
    expect(await check(client)).toBe(false)
  })

  test.each(['disconnected', 'failed', 'closed'])(
    'a peer that ICE marks %s is dead without sampling',
    async (state) => {
      const client = await establishedClient()
      let sampled = false
      client['_peer']!.getStats = (async () => {
        sampled = true
        return new Map()
      }) as unknown as RTCPeerConnection['getStats']
      client['_state'] = state
      expect(client.connected).toBe(false)
      expect(await client.streamAlive(2000)).toBe(false)
      expect(sampled).toBe(false)
    },
  )

  test('a client with no session is not alive', async () => {
    expect(await new TestClient().streamAlive(2000)).toBe(false)
  })
})
