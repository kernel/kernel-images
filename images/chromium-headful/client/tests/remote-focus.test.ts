import { afterEach, describe, expect, test } from 'bun:test'
import Vue from 'vue'
import {
  FOCUS_SETTLE_MS,
  FocusState,
  PRESS_SETTLE_MS,
  RemoteFocus,
  STREAM_STALE_MS,
  focusUrls,
  type RemoteField,
} from '../src/utils/remote-focus'

describe('focus urls', () => {
  test('sits next to the live view on the browser proxy, with its token', () => {
    expect(
      focusUrls({
        origin: 'https://proxy.example:8443',
        pathname: '/browser/live',
        search: '?jwt=a.b%2Bc&readOnly=false',
      }),
    ).toEqual({
      stream: 'https://proxy.example:8443/browser/kernel/live-view/focus?jwt=a.b%2Bc',
      blur: 'https://proxy.example:8443/browser/kernel/live-view/focus/blur?jwt=a.b%2Bc',
    })
  })

  test('is not used outside the proxy, without a token, or when turned off', () => {
    expect(focusUrls({ origin: 'http://localhost:8080', pathname: '/', search: '' })).toBe(null)
    expect(focusUrls({ origin: 'https://p', pathname: '/browser/live', search: '' })).toBe(null)
    expect(focusUrls({ origin: 'https://p', pathname: '/browser/live', search: '?jwt=x&focusSignal=off' })).toBe(null)
  })
})

// a 390x844 screen shown as a 780x1688 stream, with 87px of browser UI
const state = (over: Partial<FocusState> = {}): FocusState => ({
  mouseDowns: 0,
  focus: null,
  fields: [{ type: 'email', rect: { x: 10, y: 107, w: 100, h: 30 } }],
  viewport: { x: 0, y: 87, w: 390, h: 757 },
  pageFocused: true,
  screen: { w: 390, h: 844 },
  ...over,
})
const stream = { w: 780, h: 1688 }

const active: RemoteFocus[] = []
afterEach(() => {
  while (active.length) active.pop()!.stop()
})

function setup() {
  let clock = 0
  const states: (FocusState | null)[] = []
  const sources: any[] = []
  const focus = new RemoteFocus(
    'https://p/browser/kernel/live-view/focus?jwt=x',
    () => {
      const listeners: Record<string, (e: any) => void> = {}
      const source = {
        onmessage: null as any,
        onerror: null as any,
        closed: false,
        addEventListener: (type: string, fn: (e: any) => void) => (listeners[type] = fn),
        close: () => (source.closed = true),
        send: (s: FocusState) => source.onmessage({ data: JSON.stringify(s) }),
        ping: () => listeners.ping({}),
      }
      sources.push(source)
      return source as any
    },
    () => clock,
    (report) => states.push(report && report.state),
  )
  active.push(focus)
  return {
    focus,
    states,
    source: () => sources[sources.length - 1],
    sources,
    advance: (ms: number) => (clock += ms),
  }
}

describe('remote focus', () => {
  test('is live while the stream is current and sees a page', () => {
    const t = setup()
    t.focus.start()
    expect(t.focus.live).toBe(false)
    t.source().send(state({ viewport: null }))
    expect(t.focus.live).toBe(false)
    t.source().send(state())
    expect(t.focus.live).toBe(true)
    expect(t.states).toHaveLength(2)

    // pings keep a quiet stream current
    t.advance(STREAM_STALE_MS - 1)
    t.source().ping()
    t.advance(STREAM_STALE_MS - 1)
    expect(t.focus.live).toBe(true)
    t.advance(2)
    expect(t.focus.live).toBe(false)
  })

  test('an error reports loss of the stream, not a remote blur', () => {
    const t = setup()
    t.focus.start()
    t.source().send(state({ focus: { type: 'email' } }))
    t.source().onerror({})
    expect(t.focus.live).toBe(false)
    expect(t.states).toEqual([state({ focus: { type: 'email' } }), null])
  })

  // The live view keeps the stream in component data, for touch and desktop.
  test('a component follows the stream without observing each reported field', () => {
    const t = setup()
    const vm = new Vue({
      data: { focus: t.focus },
      computed: {
        live(): boolean {
          return this.focus.live
        },
      },
    })
    t.focus.start()
    expect(vm.live).toBe(false)
    t.source().send(state())
    expect(vm.live).toBe(true)
    expect(t.focus.state!.fields[0]).not.toHaveProperty('__ob__')
    t.source().onerror({})
    expect(vm.live).toBe(false)
  })

  test('ignores stale focus after navigation until focus changes or settles', () => {
    const t = setup()
    const plain = { type: 'textarea', targetId: 'a', seq: 1 }
    const next = { type: 'password', targetId: 'b', seq: 2 }
    const report = (focus: RemoteField | null) => t.source().send(state({ focus }))
    t.focus.start()
    report(plain)
    expect(t.focus.desktopField()).toEqual(plain)

    t.focus.invalidateFocus()
    report({ ...plain, rect: { x: 0, y: 20, w: 100, h: 30 } }) // queued geometry report for old field
    expect(t.focus.desktopField()).toBeNull()

    report(next) // focus changed: clears staleness immediately
    expect(t.focus.desktopField()).toEqual(next)

    t.focus.invalidateFocus()
    expect(t.focus.desktopField()).toBeNull()
    t.advance(FOCUS_SETTLE_MS + 1) // unchanged focus (e.g. Enter in a textarea) settles
    expect(t.focus.desktopField()).toEqual(next)

    t.focus.invalidateFocus()
    report(null) // debounced blur clears staleness too
    report(plain)
    expect(t.focus.desktopField()).toEqual(plain)
  })

  test('waits for the report of a press past the navigation settle time', () => {
    const t = setup()
    const plain = { type: 'textarea', targetId: 'a', seq: 1 }
    const report = (focus: RemoteField | null, mouseDowns = 0) => t.source().send(state({ focus, mouseDowns }))
    t.focus.start()
    report(plain)

    t.focus.pressSent()
    t.advance(FOCUS_SETTLE_MS + 1)
    t.focus.invalidateFocus() // a key after the press does not shorten the wait
    t.advance(FOCUS_SETTLE_MS + 1)
    expect(t.focus.desktopField()).toBeNull()
    const pressed = { ...plain, seq: 2 }
    report(pressed, 1)
    expect(t.focus.desktopField()).toEqual(pressed)

    t.focus.pressSent()
    t.advance(PRESS_SETTLE_MS + 1) // a press the page hid from the watcher
    expect(t.focus.desktopField()).toEqual(pressed)
  })

  test('waits for a report that has seen every press', () => {
    const t = setup()
    const a = { type: 'textarea', targetId: 'a', seq: 1 }
    const b = { type: 'text', targetId: 'b', seq: 1 }
    // the stream's count of mousedowns, which a report repeats when it saw no new one
    let seen = 0
    const report = (focus: RemoteField | null, presses = 0) =>
      t.source().send(state({ focus, mouseDowns: (seen += presses) }))
    t.focus.start()
    report(a)

    // two clicks, on one field and then another
    t.focus.pressSent()
    t.focus.pressSent()
    report(b, 1)
    expect(t.focus.desktopField()).toBeNull()
    report(a, 1)
    expect(t.focus.desktopField()).toEqual(a)

    // a double click reports the same field twice, with a new count each time
    t.focus.pressSent()
    t.focus.pressSent()
    report({ ...a, seq: 2 }, 1)
    expect(t.focus.desktopField()).toBeNull()
    report({ ...a, seq: 3 }, 1)
    expect(t.focus.desktopField()).toEqual({ ...a, seq: 3 })

    // or once, when both presses reach the page before it reports
    t.focus.pressSent()
    t.focus.pressSent()
    report({ ...a, seq: 5 }, 2)
    expect(t.focus.desktopField()).toEqual({ ...a, seq: 5 })

    // a report that saw no press, as of a scroll, answers none
    t.focus.pressSent()
    report({ ...a, seq: 5, rect: { x: 0, y: 20, w: 100, h: 30 } })
    expect(t.focus.desktopField()).toBeNull()
    report(b, 1)
    expect(t.focus.desktopField()).toEqual(b)

    // a press whose report never came is not counted against the next one
    t.focus.pressSent()
    t.advance(PRESS_SETTLE_MS + 1)
    t.focus.pressSent()
    report(a, 1)
    expect(t.focus.desktopField()).toEqual(a)

    // clicks before the stream's first report are all answered by it
    t.focus.stop()
    t.focus.pressSent()
    t.focus.pressSent()
    t.focus.start()
    t.focus.pressSent()
    report(b, 3)
    expect(t.focus.desktopField()).toEqual(b)

    // a Tab right after a click: the click's report does not answer the key
    t.focus.pressSent()
    t.focus.invalidateFocus()
    report(a, 1)
    expect(t.focus.desktopField()).toBeNull()
    report(b)
    expect(t.focus.desktopField()).toEqual(b)
  })

  test('finds the page and fields under a tap in stream pixels', () => {
    const t = setup()
    t.focus.start()
    t.source().send(state())
    // the address bar
    expect(t.focus.inViewport({ x: 300, y: 100 }, stream)).toBe(false)
    expect(t.focus.inViewport({ x: 300, y: 400 }, stream)).toBe(true)
    expect(t.focus.fieldAt({ x: 40, y: 230 }, stream)).toEqual({
      type: 'email',
      rect: { x: 10, y: 107, w: 100, h: 30 },
    })
    // a little outside the edge still counts
    expect(t.focus.fieldAt({ x: 222, y: 230 }, stream)).not.toBe(null)
    expect(t.focus.fieldAt({ x: 240, y: 230 }, stream)).toBe(null)
  })

  test('the focused field counts even when it is not among the fields a tap reaches', () => {
    const t = setup()
    t.focus.start()
    // a site's own suggestion list covers the focused box's center
    t.source().send(state({ fields: [], focus: { type: 'search', rect: { x: 10, y: 107, w: 100, h: 30 } } }))
    expect(t.focus.fieldAt({ x: 40, y: 230 }, stream)).toEqual({
      type: 'search',
      rect: { x: 10, y: 107, w: 100, h: 30 },
    })
  })

  test('ignores rects from before a scroll until new ones arrive or the scroll has settled', () => {
    const t = setup()
    t.focus.start()
    t.source().send(state())
    t.advance(100)
    t.focus.scrolled()
    expect(t.focus.fieldAt({ x: 40, y: 230 }, stream)).toBe(null)
    // a report with the same fields says nothing about the scroll
    t.advance(100)
    t.source().send(state({ focus: { type: 'email' } }))
    expect(t.focus.fieldAt({ x: 40, y: 230 }, stream)).toBe(null)
    t.source().send(state({ fields: [{ type: 'email', rect: { x: 10, y: 307, w: 100, h: 30 } }] }))
    expect(t.focus.fieldAt({ x: 40, y: 630 }, stream)).not.toBe(null)

    // a scroll that moved nothing
    t.focus.scrolled()
    t.advance(1001)
    expect(t.focus.fieldAt({ x: 40, y: 630 }, stream)).not.toBe(null)
  })

  test('a new rect for the focused field settles a scroll, even when it is not in fields', () => {
    const t = setup()
    t.focus.start()
    const focus = (y: number) => ({ type: 'search', rect: { x: 10, y, w: 100, h: 30 } })
    t.source().send(state({ fields: [], focus: focus(107) }))
    t.advance(100)
    t.focus.scrolled()
    t.advance(100)
    t.source().send(state({ fields: [], focus: focus(307) }))
    expect(t.focus.fieldAt({ x: 40, y: 630 }, stream)).not.toBe(null)
  })

  test('stop closes the stream and start opens a new one', () => {
    const t = setup()
    t.focus.start()
    t.focus.start()
    expect(t.sources).toHaveLength(1)
    t.source().send(state())
    t.focus.stop()
    expect(t.sources[0].closed).toBe(true)
    expect(t.focus.live).toBe(false)
    t.focus.start()
    expect(t.sources).toHaveLength(2)
  })
})
