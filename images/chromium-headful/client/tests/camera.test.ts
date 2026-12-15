import { afterEach, beforeEach, describe, expect, mock, test } from 'bun:test'
import { CameraController } from '../src/kernel/camera'
import type { NekoClient } from '../src/neko'

class FakeTrack {
  kind = 'video'
  contentHint = ''
  stop = mock(() => {})
}

class FakeStream {
  constructor(public tracks: FakeTrack[]) {}
  getTracks() {
    return this.tracks
  }
  getVideoTracks() {
    return this.tracks.filter((track) => track.kind === 'video')
  }
}

class FakeSender {
  getParameters() {
    return { encodings: [{}] }
  }
  setParameters = mock(async () => {})
}

let controller: CameraController
let client: {
  peerConnected: boolean
  shareLocalCamera: ReturnType<typeof mock>
  unshareLocalCamera: ReturnType<typeof mock>
}
let state: { wanted: boolean; streaming: boolean; width: number; height: number }
let stateAvailable: boolean
let sourceTracks: FakeTrack[]
let shapedTracks: FakeTrack[]
let getUserMedia: ReturnType<typeof mock>
let events: CustomEvent[]
let originalGlobals: Record<string, PropertyDescriptor | undefined>

const flush = async () => {
  for (let i = 0; i < 10; i++) await Promise.resolve()
}

beforeEach(() => {
  originalGlobals = {}
  for (const key of ['navigator', 'MediaStream', 'fetch', 'document', 'window']) {
    originalGlobals[key] = Object.getOwnPropertyDescriptor(globalThis, key)
  }
  state = { wanted: true, streaming: false, width: 1280, height: 720 }
  stateAvailable = true
  sourceTracks = []
  shapedTracks = []
  events = []
  client = {
    peerConnected: true,
    shareLocalCamera: mock(() => new FakeSender()),
    unshareLocalCamera: mock(() => {}),
  }
  getUserMedia = mock(async () => {
    const track = new FakeTrack()
    sourceTracks.push(track)
    return new FakeStream([track])
  })

  Object.defineProperty(globalThis, 'navigator', {
    value: { mediaDevices: { getUserMedia } },
    configurable: true,
  })
  Object.defineProperty(globalThis, 'MediaStream', { value: FakeStream, configurable: true })
  Object.defineProperty(globalThis, 'fetch', {
    value: mock(async () => ({ ok: stateAvailable, json: async () => state })),
    configurable: true,
  })
  Object.defineProperty(globalThis, 'document', {
    value: {
      body: { appendChild: mock(() => {}) },
      createElement: (tag: string) => {
        if (tag === 'video') {
          return {
            style: {},
            muted: false,
            playsInline: false,
            srcObject: null,
            videoWidth: 1280,
            videoHeight: 720,
            requestVideoFrameCallback: mock(() => {}),
            play: mock(async () => {}),
            remove: mock(() => {}),
          }
        }
        return {
          width: 0,
          height: 0,
          getContext: () => ({ fillRect: mock(() => {}), drawImage: mock(() => {}) }),
          captureStream: () => {
            const track = new FakeTrack()
            shapedTracks.push(track)
            return new FakeStream([track])
          },
        }
      },
    },
    configurable: true,
  })
  Object.defineProperty(globalThis, 'window', {
    value: {
      location: { pathname: '/live-view', search: '?embed=1' },
      dispatchEvent: (event: CustomEvent) => events.push(event),
      setTimeout: mock(() => 1),
      clearTimeout: mock(() => {}),
    },
    configurable: true,
  })

  controller = new CameraController(client as unknown as NekoClient)
  controller.mount()
})

afterEach(() => {
  controller.unmount()
  for (const [key, descriptor] of Object.entries(originalGlobals)) {
    if (descriptor) Object.defineProperty(globalThis, key, descriptor)
    else Reflect.deleteProperty(globalThis, key)
  }
})

describe('camera sharing', () => {
  test('requires manual consent before following page camera requests', async () => {
    await flush()

    expect(getUserMedia).not.toHaveBeenCalled()
    expect(events.some((event) => event.type === 'kernel:camera' && event.detail.available)).toBe(true)

    await controller.toggle()

    expect(getUserMedia).toHaveBeenCalledTimes(1)
    expect(client.shareLocalCamera).toHaveBeenCalledTimes(1)
    expect(controller.active).toBe(true)
  })

  test('auto-stops after the page releases the camera and follows the next request', async () => {
    await flush()
    await controller.toggle()
    state.wanted = false
    controller['idleSince'] = Date.now() - 4000

    await controller['poll']()

    expect(controller.active).toBe(false)
    expect(sourceTracks[0].stop).toHaveBeenCalledTimes(1)
    expect(shapedTracks[0].stop).toHaveBeenCalledTimes(1)

    state.wanted = true
    await controller['poll']()

    expect(getUserMedia).toHaveBeenCalledTimes(2)
    expect(controller.active).toBe(true)
  })

  test('revoking sharing access stops the camera and blocks page-driven restarts', async () => {
    await flush()
    await controller.toggle()

    controller.setAllowed(false)
    await controller['poll']()

    expect(controller.active).toBe(false)
    expect(client.unshareLocalCamera).toHaveBeenCalledTimes(1)
    expect(getUserMedia).toHaveBeenCalledTimes(1)

    controller.setAllowed(true)
    await controller['poll']()

    expect(getUserMedia).toHaveBeenCalledTimes(1)
  })

  test('a failed peer share tears down the acquired camera tracks', async () => {
    client.shareLocalCamera.mockImplementation(() => undefined)
    await flush()

    await controller.toggle()

    expect(controller.active).toBe(false)
    expect(sourceTracks[0].stop).toHaveBeenCalledTimes(1)
    expect(shapedTracks[0].stop).toHaveBeenCalledTimes(1)
    expect(events.some((event) => event.type === 'kernel:camera-error')).toBe(true)

    await controller['poll']()

    expect(getUserMedia).toHaveBeenCalledTimes(1)
  })

  test('unmount discards a camera acquired while sharing is being cancelled', async () => {
    let resolveCamera!: (stream: FakeStream) => void
    getUserMedia.mockImplementation(
      () =>
        new Promise<FakeStream>((resolve) => {
          resolveCamera = resolve
        }),
    )
    await flush()

    const pending = controller.toggle()
    controller.unmount()
    const track = new FakeTrack()
    sourceTracks.push(track)
    resolveCamera(new FakeStream([track]))
    await pending

    expect(track.stop).toHaveBeenCalledTimes(1)
    expect(client.shareLocalCamera).not.toHaveBeenCalled()
    expect(controller.active).toBe(false)
  })
})
