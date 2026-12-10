// The remote browser's focused editable element and the editable fields on
// screen, streamed by the kernel-images API at /live-view/focus. Rects are in
// remote screen pixels. When the stream is unavailable (an older image, a live
// view not served through the browser proxy) the live view falls back to the
// cursor-shape guess.

import { XK_ESCAPE, XK_F6, XK_RETURN, XK_TAB } from './text-input'
import { Point } from './touch-gestures'

export interface FieldRect {
  x: number
  y: number
  w: number
  h: number
}

export interface RemoteField {
  // an input's type, "textarea" or "contenteditable"
  type: string
  inputMode?: string
  autocomplete?: string
  enterKeyHint?: string
  autocapitalize?: string
  autocorrect?: string
  spellcheck?: string
  // a one-time code field
  code?: boolean
  rect?: FieldRect
  // the focused field's count of focus changes and taps, sent back with a blur
  seq?: number
  // Opaque element identity, not its HTML id. Only the focused field has one.
  targetId?: string
}

export interface FocusState {
  // mousedowns the pages have seen, which never decreases
  mouseDowns: number
  focus: RemoteField | null
  fields: RemoteField[]
  // the shown tab's page area; outside it is browser UI such as the address bar
  viewport: FieldRect | null
  // the page has keyboard focus, which the address bar and other browser UI take
  pageFocused: boolean
  screen: { w: number; h: number } | null
}

// A report from the stream, with what it says about where typing goes.
export interface FocusReport {
  state: FocusState
  // the field keys reach now
  observed: RemoteField | null
  // Where a desktop IME draft with no field yet was typed: the field focus had
  // settled on before this report, so that a report naming another drops the
  // draft, or else the one it names. Null while the report of a key or click
  // is still awaited.
  bindable: RemoteField | null
}

export interface StreamSize {
  w: number
  h: number
}

type EventSourceLike = Pick<EventSource, 'onmessage' | 'onerror' | 'addEventListener' | 'close'>

// the server pings every 15s
export const STREAM_STALE_MS = 40000
// a tap this close (remote px) to a field's edge still counts as on the field
const FIELD_SLOP = 4
// Rects sent before a scroll are where the fields were. A scroll that moved
// fields is reported well within this; after it, rects that did not change
// are still right.
const SCROLL_SETTLE_MS = 1000
// A click or navigation key that moved focus reports well within this; after
// it, unchanged focus (such as Enter in a textarea) is still current.
export const FOCUS_SETTLE_MS = 500
// A page may hide a mousedown from the watcher.
export const PRESS_SETTLE_MS = 5000

// The stream's URL, and the one that blurs the remote's focused field, next
// to the live view's own: the browser proxy serves the live view at
// /browser/live and the kernel-images API at /browser/kernel, both with the
// session token.
export function focusUrls(loc: { origin: string; pathname: string; search: string }) {
  const params = new URLSearchParams(loc.search)
  const jwt = params.get('jwt')
  if (!jwt || params.get('focusSignal') === 'off' || loc.pathname.replace(/\/$/, '') !== '/browser/live') return null
  const base = `${loc.origin}/browser/kernel/live-view/focus`
  const token = `?jwt=${encodeURIComponent(jwt)}`
  return { stream: base + token, blur: `${base}/blur${token}` }
}

export class RemoteFocus {
  state: FocusState | null = null
  // Presses sent but not yet observed in a focus snapshot.
  private pressesAwaited = 0
  private pressSettlesAt = -Infinity
  private keySettlesAt = -Infinity
  private source: EventSourceLike | null = null
  private expiry: ReturnType<typeof setTimeout> | null = null
  private heardAt = -Infinity
  private fieldsAt = -Infinity
  private fieldsJson = ''
  private scrolledAt = -Infinity

  constructor(
    private url: string,
    private open: (url: string) => EventSourceLike,
    private now: () => number,
    // null once the stream is lost and nothing is known of the remote's focus
    private onReport: (report: FocusReport | null) => void,
  ) {}

  get running() {
    return this.source !== null
  }

  start() {
    if (this.source) return
    const source = this.open(this.url)
    this.source = source
    source.onmessage = (e) => this.receive(e.data)
    source.addEventListener('ping', () => this.heard())
    // EventSource reconnects by itself. Until it does nothing is known, which
    // is not the same as a blur, so the keyboard is left as it is.
    source.onerror = () => this.forget()
  }

  stop() {
    if (!this.source) return
    this.source.close()
    this.source = null
    this.forget()
  }

  // The stream is current and sees a tab. Otherwise taps fall back to the
  // cursor shape.
  get live() {
    return this.state !== null && this.state.viewport !== null && this.now() - this.heardAt < STREAM_STALE_MS
  }

  // the client sent a scroll, which moves the fields
  scrolled() {
    this.scrolledAt = this.now()
  }

  // After a navigation key or typed text, a queued report may still describe
  // the old field. Hold off binding a new draft until focus changes or settles.
  invalidateFocus() {
    this.keySettlesAt = this.now() + FOCUS_SETTLE_MS
  }

  // After a click, hold off until that click's own report.
  pressSent() {
    // This press determines the destination after any preceding navigation.
    this.keySettlesAt = -Infinity
    // A stream that has yet to report answers every earlier press at once.
    if (this.state === null || this.now() > this.pressSettlesAt) this.pressesAwaited = 0
    this.pressesAwaited++
    this.pressSettlesAt = this.now() + PRESS_SETTLE_MS
  }

  private get focusStale() {
    const now = this.now()
    return (this.pressesAwaited > 0 && now <= this.pressSettlesAt) || now <= this.keySettlesAt
  }

  private get reportedField(): RemoteField | null {
    return this.live && this.state?.pageFocused ? this.state.focus : null
  }

  desktopField(): RemoteField | null {
    const field = this.reportedField
    if (!field) return null
    if (this.focusStale) return null
    return field
  }

  inViewport(p: Point, stream: StreamSize) {
    const state = this.state
    if (!this.live || !state || !state.viewport) return false
    return contains(this.toStream(state.viewport, stream), p, 0)
  }

  // The field a tap at p lands on, by the last rects sent. The focused field
  // counts wherever it is, even when something covers its center.
  fieldAt(p: Point, stream: StreamSize): RemoteField | null {
    const state = this.state
    if (!this.live || !state) return null
    const settled = this.fieldsAt > this.scrolledAt || this.now() - this.scrolledAt > SCROLL_SETTLE_MS
    if (!settled) return null
    const fields = state.focus ? [state.focus, ...state.fields] : state.fields
    for (const field of fields) {
      if (field.rect && contains(this.toStream(field.rect, stream), p, FIELD_SLOP)) return field
    }
    return null
  }

  private receive(data: string) {
    let state: FocusState
    try {
      state = JSON.parse(data)
    } catch (e) {
      return
    }
    const previousClicks = this.live && this.state ? this.state.mouseDowns : null
    const previous = this.reportedField
    // Where focus had settled before this report. A draft begun while focus
    // was held off, with no report since, was typed there.
    const settled = this.focusStale ? null : previous
    this.heard()
    // the focused field's rect counts too, since a covered field is not in fields
    const fieldsJson = JSON.stringify([state.fields, state.focus && state.focus.rect])
    if (fieldsJson !== this.fieldsJson) {
      this.fieldsJson = fieldsJson
      this.fieldsAt = this.heardAt
    }
    // Vue needs to see each new report, not to observe every field in it.
    this.state = Object.freeze(state)
    const current = this.reportedField
    const changed = current ? !sameFocus(current, previous) : previous !== null
    if (this.pressesAwaited > 0 && this.now() <= this.pressSettlesAt) {
      // Without a live baseline, fall back to the field change.
      const presses = previousClicks !== null ? Math.max(0, state.mouseDowns - previousClicks) : Number(changed)
      this.pressesAwaited = Math.max(0, this.pressesAwaited - presses)
    } else if (changed) {
      this.keySettlesAt = -Infinity
    }
    this.onReport({ state, observed: current, bindable: settled ?? this.desktopField() })
  }

  private heard() {
    this.heardAt = this.now()
    if (this.expiry !== null) clearTimeout(this.expiry)
    // A stream that stalls without an error is forgotten like one that errors.
    this.expiry = setTimeout(() => this.forget(), STREAM_STALE_MS)
  }

  private forget() {
    if (this.expiry !== null) clearTimeout(this.expiry)
    this.expiry = null
    this.pressesAwaited = 0
    this.keySettlesAt = -Infinity
    this.fieldsJson = ''
    if (this.state !== null) {
      this.state = null
      this.onReport(null)
    }
  }

  private toStream(rect: FieldRect, stream: StreamSize): FieldRect {
    const screen = this.state && this.state.screen
    const sx = screen && screen.w ? stream.w / screen.w : 1
    const sy = screen && screen.h ? stream.h / screen.h : 1
    return { x: rect.x * sx, y: rect.y * sy, w: rect.w * sx, h: rect.h * sy }
  }
}

// Keys a page or the browser may answer by moving focus.
export function movesFocus(keysym: number, modified: boolean) {
  return modified || keysym === XK_TAB || keysym === XK_RETURN || keysym === XK_ESCAPE || keysym === XK_F6
}

// Rects move on scroll without changing the input destination.
export function sameFocus(a: RemoteField, b: RemoteField | null) {
  return !!b && a.targetId === b.targetId && a.seq === b.seq && a.type === b.type
}

function contains(rect: FieldRect, p: Point, slop: number) {
  return p.x >= rect.x - slop && p.x <= rect.x + rect.w + slop && p.y >= rect.y - slop && p.y <= rect.y + rect.h + slop
}
