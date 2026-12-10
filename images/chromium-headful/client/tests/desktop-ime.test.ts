import { afterEach, describe, expect, jest, test } from 'bun:test'
import { readFileSync } from 'node:fs'
import { runInNewContext } from 'node:vm'
import ts from 'typescript'
import { compileToFunctions, parseComponent } from 'vue-template-compiler'
import { Component, Vue } from 'vue-property-decorator'
import { FOCUS_SETTLE_MS, RemoteFocus, STREAM_STALE_MS, type RemoteField } from '../src/utils/remote-focus'
import * as remoteFocus from '../src/utils/remote-focus'
import createKeyboard from '../src/utils/guacamole-keyboard'
import { TextInput, XK_BACKSPACE, XK_RETURN } from '../src/utils/text-input'
import { isModifier, typesIntoOverlay } from '../src/utils/typed-text'
import * as textInput from '../src/utils/text-input'
import { DesktopIme } from '../src/utils/desktop-ime'

// Load the video class without its child components or media player.
const page: { body: object; activeElement?: object; hasFocus: () => boolean } = { body: {}, hasFocus: () => true }
const component = parseComponent(readFileSync(new URL('../src/components/video.vue', import.meta.url), 'utf8'))
const compiled = ts.transpileModule(component.script!.content, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2020, experimentalDecorators: true },
}).outputText

function videoClass() {
  const exports: { default?: typeof Vue } = {}
  const noDecorator = () => () => undefined
  runInNewContext(compiled, {
    exports,
    require: (name: string) => {
      if (name === 'vue-property-decorator') {
        return {
          Vue,
          Component: () => (type: unknown) => type,
          Ref: noDecorator,
          Watch: noDecorator,
          Prop: noDecorator,
        }
      }
      if (name === '~/utils/guacamole-keyboard.ts') return { default: createKeyboard }
      if (name === 'resize-observer-polyfill') return { default: class {} }
      if (name === '~/utils/localstorage') return { get: () => '' }
      if (name === '~/utils/touch-controls') return { decodePosition: () => ({}) }
      if (name === '~/utils/text-input') return textInput
      if (name === '~/utils/remote-focus') return remoteFocus
      if (name === '~/utils/typed-text') return { isModifier, typesIntoOverlay }
      return {}
    },
    setTimeout,
    document: page,
    window: { setTimeout: () => 0 },
  })
  return exports.default!
}

const Video = videoClass()
const XK_LEFT = 0xff51

const activeFocus: RemoteFocus[] = []
afterEach(() => {
  while (activeFocus.length) activeFocus.pop()!.stop()
})

// The live view in a desktop browser, as far as typing goes: the overlay
// textarea, the Guacamole keyboard listening on it, and the remote field the
// keys reach. Events are the ones the browser fires for a hardware keyboard and
// for an IME; the browser applies an edit to the overlay before its input event.
function desktop(webkitKorean = true, initial = '', maxLength = Infinity) {
  const proto = Video.prototype

  // the remote field: its text and caret
  let before = initial
  let after = ''
  const keys: number[] = []
  const events: { event: string; key: number }[] = []
  const remoteKey = (event: string, key: number) => {
    events.push({ event, key })
    if (event !== 'keydown') return
    keys.push(key)
    if (isModifier(key)) return
    if (key === XK_BACKSPACE) before = Array.from(before).slice(0, -1).join('')
    else if (key === XK_RETURN) before += '\n'
    else if (key === XK_LEFT) {
      const chars = Array.from(before)
      after = (chars.pop() || '') + after
      before = chars.join('')
    } else if ((before + after).length < maxLength) before += String.fromCodePoint(key & 0x00ffffff)
  }

  const listeners: Record<string, ((e: unknown) => void)[]> = {}
  const makeOverlay = () => ({
    value: '',
    setSelectionRange: () => {},
    focus() {
      page.activeElement = this
    },
    blur() {
      page.activeElement = page.body
    },
    removeAttribute: () => {},
    addEventListener: (type: string, fn: (e: unknown) => void) => (listeners[type] ||= []).push(fn),
  })
  let el = makeOverlay()
  page.activeElement = el
  const ctx: Record<string, any> = {
    is_touch_device: false,
    overlayGeneration: 0,
    retiredOverlays: new WeakSet<object>(),
    hardwareKeysDown: new Set<string>(),
    imeKeysDown: new Set<string>(),
    connected: true,
    $nextTick(f: () => void) {
      el = ctx._overlay = makeOverlay()
      f()
    },
    hosting: true,
    locked: false,
    controlling: true,
    keepText: false,
    overlayKeys: new Set<number>(),
    keyMap: (key: number) => key,
    keyboard: createKeyboard(),
    _overlay: el,
    pressedMouseButtons: new Set<number>(),
    $client: { sendData: (event: string, data: { key: number }) => remoteKey(event, data.key) },
    unmuteOnInteraction: () => {},
    sendMousePos: (e: MouseEvent) => ({ x: e.clientX, y: e.clientY }),
  }
  for (const prop of ['inputEnabled', 'canRelease', 'desktopDraft']) {
    Object.defineProperty(ctx, prop, Object.getOwnPropertyDescriptor(proto, prop)!)
  }
  for (const name of Object.getOwnPropertyNames(proto)) {
    const descriptor = Object.getOwnPropertyDescriptor(proto, name)!
    if (typeof descriptor.value === 'function' && name !== 'constructor' && !(name in ctx)) {
      ctx[name] = descriptor.value.bind(ctx)
    }
  }
  ctx.textInput = new TextInput(remoteKey, () => false)
  ctx.desktopIme = new DesktopIme(ctx.typeDraft, ctx.draftField, webkitKorean)
  ctx.listenToKeyboard()
  ctx.keyboard.listenTo(el) // listeners on the container survive overlay replacement

  // capture listeners (the Guacamole keyboard) run before the overlay's own
  const fire = (type: string, init: Record<string, unknown>) => {
    let prevented = false
    let stopped = false
    const e = {
      type,
      shiftKey: false,
      ctrlKey: false,
      altKey: false,
      metaKey: false,
      location: 0,
      repeat: false,
      preventDefault: () => (prevented = true),
      stopImmediatePropagation: () => (stopped = true),
      getModifierState: () => false,
      ...init,
    }
    if (type === 'keydown' || type === 'keyup') ctx.onComposingKey(e)
    if (stopped) return prevented
    for (const fn of listeners[type] || []) fn(e)
    if (type === 'keydown' || type === 'keyup') ctx.onOverlayKey(e)
    return prevented
  }
  // The actual textarea value after the edit. Desktop has no sentinel.
  const input = (inputType: string, data: string | null, text: string) => {
    el.value = text
    ctx.onOverlayInput({ inputType, data, target: el })
  }
  const text = () => el.value
  const mouseDown = (y = 150) => ctx.onMouseDown({ button: 0, clientX: 100, clientY: y })
  // Deliberately no initial mouseDown: desktop can focus on hover or Tab.

  return {
    ctx,
    get el() {
      return el
    },
    keys,
    events,
    input,
    text,
    remote: () => before + after,
    draft: () => ctx.desktopIme.pending,
    fire,
    // a key the browser reports as itself; its text goes into the overlay unless the page prevents it
    key(key: string, keyCode: number) {
      const printable = key.length === 1
      let prevented = fire('keydown', { key, keyCode })
      if (printable && !prevented) {
        prevented = fire('keypress', { key, keyCode: key.charCodeAt(0), charCode: key.charCodeAt(0) })
      }
      if (printable && !prevented) input('insertText', key, text() + key)
      fire('keyup', { key, keyCode })
    },
    // a key the IME takes: keyCode 229 on the way down, the key's own code on the way up
    imeKeyDown: (key = 'Process') => fire('keydown', { key, keyCode: 229 }),
    imeKeyUp: (key: string, keyCode: number) => fire('keyup', { key, keyCode }),
    compositionStart: () => ctx.onCompositionStart({ target: el }),
    compositionEnd: (data: string, target = el) => ctx.onCompositionEnd({ data, target }),
    mouseDown,
  }
}

function focusStream(d: ReturnType<typeof desktop>, started = true) {
  let clock = 0
  const source: Pick<EventSource, 'onmessage' | 'onerror' | 'addEventListener' | 'close'> = {
    onmessage: null,
    onerror: null,
    addEventListener() {},
    close() {},
  }
  const focus = new RemoteFocus(
    '/focus',
    () => source,
    () => clock,
    d.ctx.onDesktopFocus,
  )
  activeFocus.push(focus)
  d.ctx.$accessor = { video: { resolution: { w: 800, h: 600 } } }
  d.ctx.remoteFocus = focus
  if (started) focus.start()
  // the stream's count of mousedowns, which a report repeats when it saw no new one
  let seen = 0
  return {
    focus,
    advance: (ms: number) => (clock += ms),
    error: () => source.onerror!(new Event('error')),
    report(field: RemoteField | null, pageFocused = true, mouseDowns = seen) {
      seen = mouseDowns
      const data = JSON.stringify({
        focus: field,
        pageFocused,
        mouseDowns,
        viewport: { x: 0, y: 80, w: 800, h: 520 },
        fields: [],
      })
      source.onmessage!(new MessageEvent('message', { data }))
    },
  }
}

describe('desktop keyboard', () => {
  test('sends keys as keys and keeps their text out of the overlay', () => {
    const d = desktop()
    d.key('h', 72)
    d.key('i', 73)
    d.key('Enter', 13)
    expect(d.remote()).toBe('hi\n')
    expect(d.keys).toEqual([0x68, 0x69, XK_RETURN])
    expect(d.text()).toBe('')
  })

  test('types text that arrives without a key, as from the emoji picker', () => {
    const d = desktop()
    d.key('a', 65)
    d.input('insertText', '👍', '👍')
    expect(d.remote()).toBe('a👍')
  })
})

describe('desktop IME with composition events', () => {
  // Chrome with the macOS Korean 2-Set IME: every keydown is keyCode 229, and
  // the syllable being typed is a composition
  const compose = (d: ReturnType<typeof desktop>, steps: string[]) => {
    d.imeKeyDown()
    d.compositionStart()
    for (const [i, step] of steps.entries()) {
      if (i > 0) d.imeKeyDown()
      d.input('insertCompositionText', step, step)
    }
  }

  test('shows the syllable being composed and keeps the space that commits it', () => {
    const d = desktop()
    compose(d, ['ㅇ'])
    expect(d.draft()).toBe('ㅇ')
    d.imeKeyDown()
    d.input('insertCompositionText', '아', '아')
    expect(d.draft()).toBe('아')
    d.imeKeyDown()
    d.input('insertCompositionText', '안', '안')
    expect(d.draft()).toBe('안')

    // the space ends the composition and is then inserted as text
    d.imeKeyDown()
    d.input('insertCompositionText', '안', '안')
    d.compositionEnd('안')
    d.input('insertText', ' ', ' ')
    d.imeKeyUp(' ', 32)
    expect(d.remote()).toBe('안 ')

    compose(d, ['ㄴ', '녀', '녕'])
    d.compositionEnd('녕')
    expect(d.remote()).toBe('안 녕')
  })

  test('a consonant that moves to the next syllable commits one and starts the next', () => {
    const d = desktop()
    compose(d, ['ㅎ', '하', '한'])
    // ㄱ after 한 could still join it; ㅡ after that shows it began 그
    d.imeKeyDown()
    d.input('insertCompositionText', '한', '한')
    d.compositionEnd('한')
    d.compositionStart()
    d.input('insertCompositionText', 'ㄱ', 'ㄱ')
    d.imeKeyDown()
    d.input('insertCompositionText', '그', '그')
    d.compositionEnd('그')
    expect(d.remote()).toBe('한그')
    expect(d.keys.filter((k) => k === XK_BACKSPACE)).toHaveLength(0)
  })

  test('replaces the reading with the conversion, and the Enter that accepts it types no line break', () => {
    const d = desktop()
    compose(d, ['に', 'にほ', 'にほん', 'にほんご'])
    expect(d.draft()).toBe('にほんご')
    d.imeKeyDown()
    d.input('insertCompositionText', '日本語', '日本語')
    expect(d.draft()).toBe('日本語')
    expect(d.remote()).toBe('')
    d.imeKeyDown('Enter')
    d.compositionEnd('日本語')
    expect(d.remote()).toBe('日本語')
    expect(d.keys).not.toContain(XK_RETURN)
  })

  test('follows a commit that deletes the composition and inserts its text (Safari)', () => {
    const d = desktop()
    compose(d, ['に', 'にほ'])
    d.input('insertCompositionText', '日本', '日本')
    d.input('deleteCompositionText', null, '')
    d.input('insertFromComposition', '日本', '日本')
    d.compositionEnd('日本')
    d.imeKeyDown('Enter')
    expect(d.remote()).toBe('日本')
  })

  test('an input event after compositionend (Firefox) types nothing more', () => {
    const d = desktop()
    compose(d, ['ㅇ', '아'])
    d.compositionEnd('아')
    d.input('insertCompositionText', '아', '아')
    d.input('insertText', '아', '')
    expect(d.remote()).toBe('아')
  })

  test('a cancelled composition leaves prior text untouched without backspacing', () => {
    const d = desktop(false, 'old')
    compose(d, ['に', 'にほ'])
    d.fire('keydown', { key: 'Escape', keyCode: 27, isComposing: true })
    d.input('insertCompositionText', '', '')
    d.compositionEnd('')
    expect(d.remote()).toBe('old')
    expect(d.keys).toEqual([])
  })

  test('an IME-owned shortcut does not synthesize Ctrl on keyup or cancel the draft, even after an unmatched Meta shortcut', () => {
    const d = desktop(false)
    // macOS never fires keyup for a key pressed while Meta is held.
    d.fire('keydown', { key: 'Meta', code: 'MetaLeft', keyCode: 91, metaKey: true })
    d.fire('keydown', { key: 'n', code: 'KeyN', keyCode: 78, metaKey: true })
    d.fire('keyup', { key: 'Meta', code: 'MetaLeft', keyCode: 91, metaKey: false })
    const beforeIme = d.events.length

    compose(d, ['に'])
    d.fire('keydown', { key: 'Control', code: 'ControlLeft', keyCode: 17, ctrlKey: true, isComposing: true })
    d.fire('keydown', { key: 'Process', code: 'KeyN', keyCode: 229, ctrlKey: true, isComposing: true })
    d.fire('keyup', { key: 'n', code: 'KeyN', keyCode: 78, ctrlKey: true, isComposing: false })
    expect(d.events.slice(beforeIme)).toEqual([])
    expect(d.draft()).toBe('に')
    d.compositionEnd('日')
    d.fire('keyup', { key: 'Control', code: 'ControlLeft', keyCode: 17 })
    expect(d.remote()).toContain('日')
    expect(d.events.slice(beforeIme)).toEqual([
      { event: 'keydown', key: textInput.charToKeysym('日') },
      { event: 'keyup', key: textInput.charToKeysym('日') },
    ])
  })

  test('a key held before composition still sends its release during composition', () => {
    const d = desktop(false)
    const shift = { key: 'Shift', code: 'ShiftLeft', keyCode: 16 }
    d.fire('keydown', { ...shift, shiftKey: true })
    compose(d, ['に'])
    d.fire('keyup', { ...shift, isComposing: true })
    expect(d.events).toEqual([
      { event: 'keydown', key: 0xffe1 },
      { event: 'keyup', key: 0xffe1 },
    ])
    d.compositionEnd('日')
    expect(d.remote()).toBe('日')
  })

  test('a hardware key that repeats during composition still sends its release', () => {
    const d = desktop(false)
    const shift = { key: 'Shift', code: 'ShiftLeft', keyCode: 16 }
    d.fire('keydown', { ...shift, shiftKey: true })
    compose(d, ['に'])
    d.fire('keydown', { ...shift, shiftKey: true, isComposing: true, repeat: true })
    d.fire('keyup', { ...shift, isComposing: true })
    expect(d.events).toEqual([
      { event: 'keydown', key: 0xffe1 },
      { event: 'keyup', key: 0xffe1 },
    ])
  })

  test('Backspace during a composition removes one letter of it', () => {
    const d = desktop()
    compose(d, ['ㅇ', '아', '안'])
    d.imeKeyDown('Backspace')
    d.input('insertCompositionText', '아', '아')
    expect(d.draft()).toBe('아')
    expect(d.keys).toEqual([])
  })
})

describe('desktop IME without composition events', () => {
  // One key the IME takes: WebKit applies the edit, then fires the keydown.
  const imeKey = (d: ReturnType<typeof desktop>, key: string, inputType: string, data: string, text: string) => {
    d.input(inputType, data, text)
    d.imeKeyDown(key)
    d.imeKeyUp(key, 229)
  }

  test('types each syllable Safari rewrites in place', () => {
    // 안녕하세요 and Enter in Safari with the macOS Korean 2-Set IME, which
    // fires no composition events (WebKit bug 274700): each syllable starts as
    // insertText and is rewritten with insertReplacementText
    const d = desktop()
    imeKey(d, 'ㅇ', 'insertText', 'ㅇ', 'ㅇ')
    expect(d.draft()).toBe('ㅇ')
    imeKey(d, 'ㅏ', 'insertReplacementText', '아', '아')
    imeKey(d, 'ㄴ', 'insertReplacementText', '안', '안')
    expect(d.draft()).toBe('안')
    d.input('insertReplacementText', '안', '안')
    imeKey(d, 'ㄴ', 'insertText', 'ㄴ', '안ㄴ')
    imeKey(d, 'ㅕ', 'insertReplacementText', '녀', '안녀')
    imeKey(d, 'ㅇ', 'insertReplacementText', '녕', '안녕')
    d.input('insertReplacementText', '녕', '안녕')
    imeKey(d, 'ㅎ', 'insertText', 'ㅎ', '안녕ㅎ')
    imeKey(d, 'ㅏ', 'insertReplacementText', '하', '안녕하')
    // ㅅ joins 하 until the next vowel takes it
    imeKey(d, 'ㅅ', 'insertReplacementText', '핫', '안녕핫')
    expect(d.remote()).toBe('안녕')
    expect(d.draft()).toBe('핫')
    d.input('insertReplacementText', '하', '안녕하')
    imeKey(d, 'ㅔ', 'insertText', '세', '안녕하세')
    imeKey(d, 'ㅇ', 'insertReplacementText', '셍', '안녕하셍')
    d.input('insertReplacementText', '세', '안녕하세')
    imeKey(d, 'ㅛ', 'insertText', '요', '안녕하세요')
    d.input('insertReplacementText', '요', '안녕하세요')
    d.key('Enter', 13)
    expect(d.remote()).toBe('안녕하세요\n')
  })

  test('types the space and punctuation the IME passes on', () => {
    const d = desktop()
    imeKey(d, 'ㅇ', 'insertText', 'ㅇ', 'ㅇ')
    imeKey(d, 'ㅏ', 'insertReplacementText', '아', '아')
    imeKey(d, ' ', 'insertText', ' ', '아 ')
    imeKey(d, 'ㅇ', 'insertText', 'ㅇ', 'ㅇ')
    imeKey(d, 'ㅏ', 'insertReplacementText', '아', '아')
    imeKey(d, '.', 'insertText', '.', '아.')
    expect(d.remote()).toBe('아 아.')
  })

  test('Backspace the IME takes removes one letter, and one it does not is a key', () => {
    const d = desktop()
    imeKey(d, 'ㅇ', 'insertText', 'ㅇ', 'ㅇ')
    imeKey(d, 'ㅏ', 'insertReplacementText', '아', '아')
    imeKey(d, 'Backspace', 'insertReplacementText', 'ㅇ', 'ㅇ')
    expect(d.draft()).toBe('ㅇ')
    imeKey(d, 'Backspace', 'deleteContentBackward', '', '')
    expect(d.remote()).toBe('')
    d.key('a', 65)
    const sent = d.keys.length
    d.key('Backspace', 8)
    expect(d.remote()).toBe('')
    expect(d.keys.slice(sent)).toEqual([XK_BACKSPACE])
  })

  test('a physical Backspace removes only the pending Safari syllable; Alt+Backspace flushes and forwards', () => {
    const d = desktop(true, 'old')
    d.input('insertText', 'ㅎ', 'ㅎ')
    d.key('Backspace', 8)
    expect(d.keys).toEqual([])
    expect(d.remote()).toBe('old')
    d.key('Backspace', 8)
    expect(d.remote()).toBe('ol')

    d.input('insertText', '아', '아')
    d.fire('keydown', { key: 'Alt', keyCode: 18, altKey: true })
    d.fire('keydown', { key: 'Backspace', keyCode: 8, altKey: true })
    d.fire('keyup', { key: 'Backspace', keyCode: 8, altKey: true })
    d.fire('keyup', { key: 'Alt', keyCode: 18, altKey: false })
    expect(d.keys).toContain(textInput.charToKeysym('아'))
    expect(d.keys.at(-1)).toBe(XK_BACKSPACE)
  })

  test('rejected input in a full field cannot erase earlier characters', () => {
    const d = desktop(true, 'abc', 3)
    d.input('insertText', 'ㅎ', 'ㅎ')
    d.input('insertReplacementText', '하', '하')
    d.input('insertText', 'ㄴ', '하ㄴ')
    d.input('insertReplacementText', '나', '하나')
    d.mouseDown()
    expect(d.keys).not.toContain(XK_BACKSPACE)
    expect(d.remote()).toBe('abc')
  })

  test('fallback insertText preserves a pending Safari syllable and ignores missing inputType', () => {
    const d = desktop(true)
    d.input('insertText', '아', '아')
    // Empty data with a non-empty value keeps the pending tail intact.
    d.input('insertText', '', '아')
    expect(d.draft()).toBe('아')
    // Insertion at offset 0 (e.g. menu bar emoji) leaves tail !== pending + data.
    d.input('insertText', '👍', '👍아')
    expect(d.remote()).toBe('아👍')
    expect(d.text()).toBe('')
    // Plain Event('input') without inputType must not throw.
    expect(() => d.ctx.onOverlayInput({ target: d.el, data: null })).not.toThrow()
  })
})

describe('desktop IME caret and control boundaries', () => {
  test('a key sent as a key puts the text typed before it out of reach', () => {
    const d = desktop()
    d.input('insertText', '아', '아')
    d.key('ArrowLeft', 37)
    expect(d.text()).toBe('')
    // the overlay starts over, so this types 나 and deletes nothing
    d.input('insertText', '나', '나')
    d.mouseDown()
    expect(d.remote()).toBe('나아')
    expect(d.keys).not.toContain(XK_BACKSPACE)
  })

  test('a modifier key leaves the syllable being typed alone', () => {
    const d = desktop()
    d.input('insertText', 'ㅎ', 'ㅎ')
    d.input('insertReplacementText', '하', '하')
    d.key('Shift', 16)
    d.input('insertReplacementText', '했', '했')
    d.mouseDown()
    expect(d.remote()).toBe('했')
  })

  test('a click puts the text typed before it out of reach', () => {
    const d = desktop()
    d.input('insertText', '아', '아')
    d.mouseDown()
    expect(d.text()).toBe('')
    d.input('insertText', '나', '나')
    d.mouseDown()
    expect(d.remote()).toBe('아나')
    expect(d.keys).not.toContain(XK_BACKSPACE)
  })

  test('a click commits the syllable still being composed, once and before the click', () => {
    const d = desktop(false)
    d.imeKeyDown()
    d.compositionStart()
    d.input('insertCompositionText', '안', '안')
    d.compositionEnd('안')
    d.compositionStart()
    d.input('insertCompositionText', '녕', '녕')
    const composing = d.el
    composing.blur = () => {
      page.activeElement = page.body
      d.compositionEnd('녕', composing)
      d.ctx.onOverlayBlur()
    }
    d.mouseDown()
    d.compositionEnd('녕', composing)
    expect(d.remote()).toBe('안녕')
    expect(d.events.map((e) => e.event).slice(-3)).toEqual(['keydown', 'keyup', 'mousedown'])
  })

  test('Escape sent as a key drops the composition', () => {
    const d = desktop(false)
    d.compositionStart()
    d.input('insertCompositionText', 'に', 'に')
    d.key('Escape', 27)
    expect(d.draft()).toBe('')
    expect(d.keys).toEqual([0xff1b])
  })

  test('a click during composition commits it, retires the overlay without refocusing it before replacement, and ignores late events', () => {
    const d = desktop()
    d.ctx.overlayFocused = true
    let resets = 0
    d.ctx.resetKeyboard = () => resets++
    const ticks: (() => void)[] = []
    d.ctx.$nextTick = (fn: () => void) => ticks.push(fn)

    // Prior committed text must never be replayed when a later draft is interrupted.
    d.compositionStart()
    d.input('insertCompositionText', '前', '前')
    d.compositionEnd('前')

    const cancelled = d.el
    let retiringFocuses = 0
    const origFocus = cancelled.focus.bind(cancelled)
    cancelled.focus = () => {
      retiringFocuses++
      origFocus()
    }
    cancelled.blur = () => {
      page.activeElement = page.body
      // This browser delivers compositionend synchronously on blur.
      if (cancelled.value) d.compositionEnd(cancelled.value, cancelled)
      d.ctx.onOverlayBlur()
    }

    d.imeKeyDown()
    d.compositionStart()
    d.input('insertCompositionText', 'に', 'に')
    d.mouseDown()
    expect(retiringFocuses).toBe(0)
    expect(page.activeElement).toBe(page.body)
    expect(resets).toBe(0)

    let clipboardReads = 0
    d.ctx.syncClipboard = () => clipboardReads++
    const replacement = {
      value: '',
      setSelectionRange: () => {},
      focus() {
        page.activeElement = this
        d.ctx.onOverlayFocus({ target: this })
      },
      blur() {
        page.activeElement = page.body
      },
    }
    d.ctx._overlay = replacement
    for (const tick of ticks) tick()
    expect(page.activeElement).toBe(replacement)
    // taking over the retired overlay's focus is not a new focus
    expect(clipboardReads).toBe(0)
    expect(d.ctx.overlayFocused).toBe(true)
    expect(d.remote()).toBe('前に')
    expect(replacement.value).toBe('')

    // Subsequent typing in the newly clicked field ignores late events on the retired textarea.
    d.imeKeyDown()
    d.ctx.onCompositionStart({ target: replacement })
    replacement.value = 'ほんご'
    d.ctx.onOverlayInput({ inputType: 'insertCompositionText', data: 'ほんご', target: replacement })
    d.compositionEnd('に', cancelled)
    d.ctx.onOverlayInput({ inputType: 'insertFromComposition', data: 'に', target: cancelled })
    expect(d.draft()).toBe('ほんご')
    expect(d.remote()).toBe('前に')
    d.compositionEnd('ほんご', replacement)
    expect(d.remote()).toBe('前にほんご')
  })

  test('typing resumes if WebKit drops compositionend on blur', () => {
    const d = desktop()
    let blurs = 0
    d.el.blur = () => {
      page.activeElement = page.body
      blurs++
    } // no compositionend
    d.compositionStart()
    d.input('insertCompositionText', '前', '前')
    d.mouseDown()
    d.key('a', 65)
    expect(blurs).toBe(1)
    d.input('insertText', 'ㄴ', 'ㄴ')
    d.input('insertReplacementText', '나', '나')
    d.compositionEnd('前') // a late end must not consume the new syllable or repeat the click's commit
    expect(d.draft()).toBe('나')
    d.key('Enter', 13)
    expect(d.remote()).toBe('前a나\n')
  })

  test('leaving the window during composition commits it, and typing resumes on return', () => {
    const d = desktop(false)
    d.ctx.tapKeyboard = { blur() {} }
    d.ctx.focusKeyboard = { blur() {} }
    const leave = () => {
      const composing = d.el
      d.imeKeyDown()
      d.compositionStart()
      d.input('insertCompositionText', '음', '음')
      d.ctx.onOverlayBlur()
      // the retired overlay leaves the document, and the focus goes with it
      if (page.activeElement === composing) page.activeElement = page.body
      d.compositionEnd('음', composing)
    }

    // the window loses focus with the overlay still its active element
    page.hasFocus = () => false
    leave()
    page.hasFocus = () => true
    expect(d.remote()).toBe('음')
    d.ctx.restoreOverlayFocus()
    expect(page.activeElement).toBe(d.el)
    d.key('Enter', 13)
    d.imeKeyDown()
    d.compositionStart()
    d.input('insertCompositionText', '다', '다')
    d.compositionEnd('다')
    expect(d.remote()).toBe('음\n다')

    // focus that went to another element is not taken back
    const other = {}
    d.el.blur = () => {
      page.activeElement = other
    }
    d.el.blur()
    leave()
    d.ctx.restoreOverlayFocus()
    expect(page.activeElement).toBe(other)
    page.activeElement = page.body
    d.ctx.restoreOverlayFocus()
    expect(page.activeElement).toBe(page.body)
  })

  test('locking with a key held releases it on the remote once', () => {
    const d = desktop(false)
    d.fire('keydown', { key: 'Control', code: 'ControlLeft', keyCode: 17, location: 1, ctrlKey: true })
    d.ctx.locked = true
    d.ctx.onInputEnabledChanged(false)
    d.fire('keyup', { key: 'Control', code: 'ControlLeft', keyCode: 17, location: 1 })
    d.ctx.locked = false
    d.ctx.onInputEnabledChanged(true)
    d.key('a', 65)
    expect(d.events).toEqual([
      { event: 'keydown', key: 0xffe3 },
      { event: 'keyup', key: 0xffe3 },
      { event: 'keydown', key: 0x61 },
      { event: 'keyup', key: 0x61 },
    ])
    expect(d.remote()).toBe('a')
  })

  test.each([
    { hosting: false },
    { readOnly: true },
    { controlLocked: true, implicitHosting: true },
    { connected: false },
  ])(
    'sends no key release after access is lost: %o',
    (state) => {
      const d = desktop(false)
      d.fire('keydown', { key: 'Control', code: 'ControlLeft', keyCode: 17, location: 1, ctrlKey: true })
      Object.assign(d.ctx, state, { locked: true })
      d.ctx.onInputEnabledChanged(false)
      // nor a stale one at a later lock
      Object.assign(d.ctx, { hosting: true, readOnly: false, controlLocked: false, connected: true })
      d.ctx.onInputEnabledChanged(false)
      expect(d.events).toEqual([{ event: 'keydown', key: 0xffe3 }])
    },
  )

  test('a host who keeps control under a control lock still releases what is held', () => {
    const d = desktop(false)
    Object.assign(d.ctx, { controlLocked: true, implicitHosting: false })
    d.mouseDown()
    d.ctx.onWindowMouseUp({ button: 0 })
    expect(d.events.at(-1)).toEqual({ event: 'mouseup', key: 1 })

    d.mouseDown()
    d.fire('keydown', { key: 'Control', code: 'ControlLeft', keyCode: 17, location: 1, ctrlKey: true })
    const held = d.events.length
    d.ctx.locked = true
    d.ctx.onInputEnabledChanged(false)
    expect(d.events.slice(held)).toEqual([
      { event: 'keyup', key: 0xffe3 },
      { event: 'mouseup', key: 1 },
    ])
  })

  test('losing control drops drafts and clears tracked key, overlay, and mouse state', () => {
    const d = desktop(true, 'old')
    // Locked before input arrives: drops both eventless inserts and compositions.
    d.ctx.locked = true
    d.input('insertText', '아', '아')
    d.compositionStart()
    d.input('insertCompositionText', '아', '아')
    d.compositionEnd('아')
    expect(d.remote()).toBe('old')
    expect(d.text()).toBe('')

    // Losing control mid-input clears active composition, Shift, IME, overlayKeys, and held buttons.
    d.ctx.locked = false
    d.mouseDown()
    d.input('insertText', 'ㅎ', 'ㅎ')
    d.fire('keydown', { key: 'Backspace', keyCode: 8 })
    d.fire('keydown', { key: 'Shift', code: 'ShiftLeft', keyCode: 16 })
    d.compositionStart()
    d.fire('keydown', { key: 'Process', code: 'KeyA', keyCode: 229, isComposing: true })
    d.input('insertCompositionText', 'あ', 'あ')
    const held = d.events.length
    d.ctx.locked = true
    d.ctx.onInputEnabledChanged(false)
    // Shift and the button were down on the remote; Backspace only edited the draft.
    expect(d.events.slice(held)).toEqual([
      { event: 'keyup', key: 0xffe1 },
      { event: 'mouseup', key: 1 },
    ])
    expect(d.draft()).toBe('')
    expect(d.ctx.hardwareKeysDown.size).toBe(0)
    expect(d.ctx.imeKeysDown.size).toBe(0)
    expect(d.ctx.overlayKeys.size).toBe(0)
    expect(d.ctx.pressedMouseButtons.size).toBe(0)
    d.fire('keyup', { key: 'Backspace', keyCode: 8 })

    // Regaining control neither commits the cancelled draft nor swallows later keys.
    d.ctx.locked = false
    d.ctx.onInputEnabledChanged(true)
    d.compositionEnd('日本')
    const before = d.events.length
    d.fire('keydown', { key: 'Shift', code: 'ShiftLeft', keyCode: 16 })
    d.key('Backspace', 8)
    expect(d.events.slice(before)).toEqual([
      { event: 'keydown', key: 0xffe1 },
      { event: 'keydown', key: XK_BACKSPACE },
      { event: 'keyup', key: XK_BACKSPACE },
    ])
    expect(d.remote()).toBe('ol')
  })

  test('mouse release outside the overlay releases held buttons cleanly', () => {
    const d = desktop(false)
    d.ctx.$accessor = { remote: { syncKeyboardModifierState: () => {} } }
    d.ctx.syncClipboard = () => {}

    // Drag-select past the overlay edge and release on window.
    d.mouseDown()
    d.ctx.onWindowMouseUp({ button: 0 })
    expect(d.ctx.pressedMouseButtons.size).toBe(0)
    expect(d.events.at(-1)).toEqual({ event: 'mouseup', key: 1 })

    // Release outside a cross-origin iframe and move back in with no buttons held.
    d.mouseDown()
    d.ctx.onMouseEnter({ buttons: 0, getModifierState: () => false })
    expect(d.ctx.pressedMouseButtons.size).toBe(0)
    expect(d.events.at(-1)).toEqual({ event: 'mouseup', key: 1 })
  })
})

describe('desktop IME remote focus tracking', () => {
  const textarea = { type: 'textarea', targetId: 'a', seq: 1 }

  test('a paste completing after compositionstart leaves the new composition alone', async () => {
    const d = desktop()
    const f = focusStream(d)
    f.report(textarea)
    d.ctx.clipboard = 'clipboard text'
    d.input('insertText', '가', '가')
    const paste = d.ctx.onPaste({ clipboardData: { getData: () => d.ctx.clipboard } })
    expect(d.remote()).toBe('가')
    d.compositionStart()
    d.input('insertCompositionText', 'に', 'に')
    await paste
    f.report({ ...textarea, rect: { x: 0, y: 10, w: 20, h: 20 } })
    expect(d.draft()).toBe('に')
    d.compositionEnd('日')
    expect(d.remote().endsWith('日')).toBe(true)
  })

  test('Tab, Escape, F6, and Alt navigation ignore stale reports until focus updates or settles', () => {
    const d = desktop(false)
    const f = focusStream(d)
    f.report(textarea)

    // Draft started right after Tab survives a queued report for the old field and binds the new one.
    d.key('Tab', 9)
    d.compositionStart()
    d.input('insertCompositionText', '丙', '丙')
    f.report({ ...textarea, rect: { x: 0, y: 10, w: 20, h: 20 } })
    const next = { ...textarea, targetId: 'b', seq: 2 }
    f.report(next)
    expect(d.draft()).toBe('丙')
    d.compositionEnd('丙')
    expect(d.keys).toEqual([0xff09, textInput.charToKeysym('丙')])

    for (const nav of [
      () => d.key('Escape', 27),
      () => d.key('F6', 117),
      () => {
        d.fire('keydown', { key: 'Alt', keyCode: 18, altKey: true })
        d.fire('keydown', { key: 'd', keyCode: 68, altKey: true })
        d.fire('keyup', { key: 'd', keyCode: 68, altKey: true })
        d.fire('keyup', { key: 'Alt', keyCode: 18 })
      },
    ]) {
      nav()
      expect(f.focus.desktopField()).toBeNull()
      f.advance(FOCUS_SETTLE_MS + 1)
      expect(f.focus.desktopField()).toEqual(next)
    }
  })

  test('a draft started right after Enter is dropped when focus moves after it settled', () => {
    const next = { ...textarea, targetId: 'b', seq: 2 }
    for (const moved of [next, null]) {
      const d = desktop(false)
      const f = focusStream(d)
      f.report(textarea)
      d.key('Enter', 13)
      d.compositionStart()
      d.input('insertCompositionText', 'にほんご', 'にほんご')
      // Enter left focus where it was. The page moves it later.
      f.advance(FOCUS_SETTLE_MS + 1)
      f.report(moved)
      expect(d.draft()).toBe('')
      d.compositionEnd('日本語')
      expect(d.keys).toEqual([XK_RETURN])
    }

    // A report that leaves focus where it settled binds the draft there.
    const d = desktop(false)
    const f = focusStream(d)
    f.report(textarea)
    d.key('Enter', 13)
    d.compositionStart()
    d.input('insertCompositionText', '丙', '丙')
    f.advance(FOCUS_SETTLE_MS + 1)
    f.report({ ...textarea, rect: { x: 0, y: 10, w: 20, h: 20 } })
    expect(d.draft()).toBe('丙')
    f.report(next)
    expect(d.draft()).toBe('')
  })

  test('a draft started as typed text moves focus follows it; a later change still drops it', () => {
    const next = { ...textarea, targetId: 'b', seq: 2 }
    // Chrome: the syllable that ends one composition starts the next
    const d = desktop(false)
    const f = focusStream(d)
    f.report(textarea)
    d.compositionStart()
    d.input('insertCompositionText', '한', '한')
    d.compositionEnd('한')
    d.compositionStart()
    d.input('insertCompositionText', 'ㄱ', 'ㄱ')
    // the page answers 한 by replacing the field
    f.report(next)
    d.input('insertCompositionText', '그', '그')
    expect(d.draft()).toBe('그')
    d.compositionEnd('그')
    expect(d.remote()).toBe('한그')

    d.compositionStart()
    d.input('insertCompositionText', 'ㄹ', 'ㄹ')
    f.advance(FOCUS_SETTLE_MS + 1)
    f.report({ ...textarea, targetId: 'c', seq: 3 })
    expect(d.draft()).toBe('')

    // Safari: an insertion commits the syllable before it
    const s = desktop()
    const g = focusStream(s)
    g.report(textarea)
    s.input('insertText', '한', '한')
    s.input('insertText', 'ㄱ', '한ㄱ')
    g.report(next)
    expect(s.draft()).toBe('ㄱ')
    g.advance(FOCUS_SETTLE_MS + 1)
    g.report({ ...textarea, targetId: 'c', seq: 3 })
    expect(s.draft()).toBe('')
    expect(s.remote()).toBe('한')
  })

  test('losing the stream keeps a draft, which binds to the field reported on return', () => {
    // bound when it starts, or started unbound right after Enter
    for (const afterEnter of [false, true]) {
      const d = desktop(false)
      const f = focusStream(d)
      f.report(textarea)
      if (afterEnter) d.key('Enter', 13)
      d.compositionStart()
      d.input('insertCompositionText', '日', '日')
      f.advance(FOCUS_SETTLE_MS + 1)
      f.error()
      expect(d.draft()).toBe('日')
      // a stream that comes back has new ids for the same fields
      f.report({ ...textarea, targetId: 'b', seq: 7 })
      expect(d.draft()).toBe('日')
      f.report({ ...textarea, targetId: 'c', seq: 8 })
      expect(d.draft()).toBe('')
    }
  })

  test('a click before the focus stream opens binds cleanly once the stream reports', () => {
    const d = desktop(false)
    const f = focusStream(d, false)
    d.ctx.overlayFocused = true
    d.mouseDown()
    d.ctx.onMouseUp({ button: 0 })
    d.compositionStart()
    d.input('insertCompositionText', '甲', '甲')
    d.ctx.updateFocusStream()
    f.report(textarea)
    expect(f.focus.desktopField()).toEqual(textarea)
    d.compositionEnd('甲')
    expect(d.remote()).toBe('甲')
  })

  test('a late report of the click before a draft binds it; a later change still drops it', () => {
    for (const clicked of [
      { ...textarea, seq: 2 },
      { type: 'text', targetId: 'b', seq: 2 },
    ]) {
      const d = desktop(false)
      const f = focusStream(d)
      f.report(textarea)
      d.mouseDown()
      d.ctx.onMouseUp({ button: 0 })
      f.advance(FOCUS_SETTLE_MS + 200)
      d.compositionStart()
      d.input('insertCompositionText', 'にほんご', 'にほんご')
      f.report(clicked, true, 1)
      expect(d.draft()).toBe('にほんご')
      f.report({ ...clicked, targetId: 'c', seq: 3 })
      expect(d.draft()).toBe('')
      d.compositionEnd('日本語')
      expect(d.remote()).toBe('')
    }
  })

  test('an address-bar click is not counted against the next page click', () => {
    for (const mode of ['page blur', 'focus emulation', 'no initial snapshot']) {
      const d = desktop(false)
      const f = focusStream(d)
      if (mode !== 'no initial snapshot') f.report(textarea, true, 0)
      d.mouseDown(30)
      d.ctx.onMouseUp({ button: 0 })
      // Focus emulation can keep the page focused even in the address bar.
      if (mode !== 'focus emulation') f.report(null, false, 0)
      d.mouseDown(150)
      d.ctx.onMouseUp({ button: 0 })
      f.report({ ...textarea, targetId: 'b', seq: 2 }, true, 1)
      d.compositionStart()
      d.input('insertCompositionText', '한', '한')
      f.report({ ...textarea, targetId: 'c', seq: 3 }, true, 1)
      d.compositionEnd('한')
      expect(d.remote()).toBe('')
    }
  })

  test('a coalesced click report still binds the draft to the clicked field', () => {
    const d = desktop(false)
    const f = focusStream(d)
    f.report(textarea, true, 0)
    for (let i = 0; i < 2; i++) {
      d.mouseDown()
      d.ctx.onMouseUp({ button: 0 })
    }
    f.report({ ...textarea, targetId: 'b', seq: 4 }, true, 2)
    d.compositionStart()
    d.input('insertCompositionText', '한', '한')
    f.report({ ...textarea, targetId: 'c', seq: 5 }, true, 2)
    d.compositionEnd('한')
    expect(d.remote()).toBe('')
  })

  test('a hardware letter can advance focus just before composition starts', () => {
    const d = desktop(false)
    const f = focusStream(d)
    f.report(textarea)
    d.key('a', 65)
    d.compositionStart()
    d.input('insertCompositionText', '한', '한')
    f.report({ ...textarea, targetId: 'b', seq: 2 })
    d.compositionEnd('한')
    expect(d.remote()).toBe('a한')
  })

  test('a draft started after two quick clicks waits for the second click\'s report', () => {
    for (const [first, second] of [
      [{ type: 'text', targetId: 'b', seq: 1 }, { type: 'text', targetId: 'c', seq: 1 }],
      // a double click on one field
      [{ ...textarea, seq: 2 }, { ...textarea, seq: 3 }],
    ]) {
      for (const startsBetweenReports of [false, true]) {
        const d = desktop(false)
        const f = focusStream(d)
        f.report(textarea, true, 10)
        d.mouseDown()
        d.ctx.onMouseUp({ button: 0 })
        d.mouseDown()
        d.ctx.onMouseUp({ button: 0 })
        const start = () => {
          d.compositionStart()
          d.input('insertCompositionText', '日', '日')
        }
        if (!startsBetweenReports) start()
        f.report(first, true, 11)
        if (startsBetweenReports) start()
        f.report(second, true, 12)
        expect(d.draft()).toBe('日')
        d.compositionEnd('日')
        expect(d.remote()).toBe('日')

        // bound to the second click's field, a change still drops the next draft
        f.advance(FOCUS_SETTLE_MS + 1)
        start()
        f.report({ type: 'text', targetId: 'd', seq: 1 })
        expect(d.draft()).toBe('')
      }
    }
  })

  test('the preview always shows dots, field changes discard the draft and a lost stream keeps it', async () => {
    const { data, methods, computed } = Component(Video).options
    const preview = component.template!.content.match(/<span\b[^>]*class="ime-preview"[^>]*>[\s\S]*?<\/span>/)![0]
    const { render } = compileToFunctions(preview)
    let rendered = ''
    const sent: string[] = []
    const vm = new Vue({
      data,
      methods,
      computed: { ...computed, inputEnabled: () => true, is_touch_device: () => false },
      render() {
        const node = render.call(this)
        rendered = node.children?.[0]?.text?.trim() || ''
        return node
      },
    }).$mount()
    // a retired overlay is replaced, as the keyed textarea is
    const overlays: object[] = []
    Object.defineProperty(vm, '_overlay', {
      get: () => (overlays[vm.overlayGeneration] ||= { value: '', blur() {}, focus() {} }),
    })
    jest.useFakeTimers()
    try {
      const source: Pick<EventSource, 'onmessage' | 'onerror' | 'addEventListener' | 'close'> = {
        onmessage: null,
        onerror: null,
        addEventListener: () => {},
        close: () => {},
      }
      vm.remoteFocus = new RemoteFocus(
        '/focus',
        () => source,
        () => performance.now(),
        (report) => vm.onDesktopFocus(report),
      )
      vm.remoteFocus.start()
      vm.desktopIme = new DesktopIme((text) => sent.push(text), vm.draftField, true)
      const compose = (text: string) => {
        vm.onCompositionStart({ target: vm._overlay })
        vm._overlay.value = text
        vm.onOverlayInput({ target: vm._overlay, inputType: 'insertCompositionText', data: text })
      }
      const report = async (focus: RemoteField | null, pageFocused = true) => {
        const data = JSON.stringify({
          mouseDowns: 0,
          focus,
          viewport: { x: 0, y: 0, w: 800, h: 600 },
          pageFocused,
          fields: [],
        })
        source.onmessage!(new MessageEvent('message', { data }))
        await Vue.nextTick()
      }
      const plain = { type: 'textarea', targetId: 'field-a', seq: 1 }

      // Always renders dots, even in a plain field, and commits once.
      compose('あ')
      await Vue.nextTick()
      expect(rendered).toBe('•••')
      await report(plain)
      expect(rendered).toBe('•••')
      vm.onCompositionEnd({ target: vm._overlay, data: 'あ' })
      expect(sent).toEqual(['あ'])

      // Scrolling keeps the draft; moving to another element cancels it.
      compose('い')
      await report({ ...plain, rect: { x: 0, y: 50, w: 20, h: 20 } })
      expect(rendered).toBe('•••')
      await report({ ...plain, targetId: 'same-looking-field-in-another-frame' })
      expect(rendered).toBe('')
      vm.onCompositionEnd({ target: vm._overlay, data: 'い' })
      expect(sent).toEqual(['あ'])

      // Focus leaving and returning between reports (seq change) cancels the draft.
      await report(plain)
      compose('う')
      await report({ ...plain, seq: 3 })
      expect(rendered).toBe('')
      vm.onCompositionEnd({ target: vm._overlay, data: 'う' })
      expect(sent).toEqual(['あ'])

      // A silent stream stall is not a field change, and keeps the draft.
      compose('う')
      jest.advanceTimersByTime(STREAM_STALE_MS)
      await Vue.nextTick()
      expect(rendered).toBe('•••')
      await report(plain)
      vm.onCompositionEnd({ target: vm._overlay, data: 'う' })
      expect(sent).toEqual(['あ', 'う'])

      // Same element mutating type (e.g. text -> password) cancels the draft.
      compose('え')
      await report({ ...plain, type: 'password' })
      expect(rendered).toBe('')
      vm.onCompositionEnd({ target: vm._overlay, data: 'え' })
      expect(sent).toEqual(['あ', 'う'])

      // Eventless WebKit syllable is also discarded on remote blur.
      vm._overlay.value = '아'
      vm.onOverlayInput({ target: vm._overlay, inputType: 'insertText', data: '아' })
      await report(null, false)
      vm.finishDesktopIme(true)
      expect(sent).toEqual(['あ', 'う'])

      // Nor is a stream error.
      await report(plain)
      compose('え')
      source.onerror!(new Event('error'))
      await Vue.nextTick()
      expect(rendered).toBe('•••')
      vm.onCompositionEnd({ target: vm._overlay, data: 'え' })
      expect(sent).toEqual(['あ', 'う', 'え'])
    } finally {
      vm.remoteFocus?.stop()
      jest.useRealTimers()
      vm.$destroy()
    }
  })
})
