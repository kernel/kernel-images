import { describe, expect, jest, test } from 'bun:test'
import { readFileSync } from 'node:fs'
import { runInNewContext } from 'node:vm'
import ts from 'typescript'
import { parseComponent } from 'vue-template-compiler'
import { Component, Vue } from 'vue-property-decorator'
import { RemoteFocus, STREAM_STALE_MS, type RemoteField } from '../src/utils/remote-focus'
import createKeyboard from '../src/utils/guacamole-keyboard'
import { TextInput, XK_BACKSPACE, XK_RETURN } from '../src/utils/text-input'
import { isModifier } from '../src/utils/typed-text'
import * as textInput from '../src/utils/text-input'
import { DesktopIme } from '../src/utils/desktop-ime'

// Load the video class without its child components or media player.
const page: { body: object; activeElement?: object } = { body: {} }
const script = parseComponent(readFileSync(new URL('../src/components/video.vue', import.meta.url), 'utf8')).script!
  .content
const compiled = ts.transpileModule(script, {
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
      if (name === '~/utils/typed-text') return { isModifier }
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
    addEventListener: (type: string, fn: (e: unknown) => void) => (listeners[type] ||= []).push(fn),
  })
  let el = makeOverlay()
  page.activeElement = el
  const ctx: Record<string, any> = {
    is_touch_device: false,
    overlayGeneration: 0,
    focusKeysDown: new Set<number>(),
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
    sendMousePos: () => {},
  }
  for (const prop of ['inputEnabled', 'desktopDraft', 'desktopField', 'imePreview']) {
    Object.defineProperty(ctx, prop, Object.getOwnPropertyDescriptor(proto, prop)!)
  }
  for (const name of Object.getOwnPropertyNames(proto)) {
    const descriptor = Object.getOwnPropertyDescriptor(proto, name)!
    if (typeof descriptor.value === 'function' && name !== 'constructor' && !(name in ctx)) {
      ctx[name] = descriptor.value.bind(ctx)
    }
  }
  ctx.textInput = new TextInput(remoteKey, () => false)
  ctx.desktopIme = new DesktopIme((text) => ctx.textInput.type(text), webkitKorean, ctx.requestFocusSync)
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
  const mouseDown = () => ctx.onMouseDown({ button: 0 })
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

  test('a cancelled composition is removed', () => {
    const d = desktop()
    d.key('a', 65)
    compose(d, ['に', 'にほ'])
    d.imeKeyDown('Escape')
    d.input('insertCompositionText', '', '')
    d.compositionEnd('')
    expect(d.remote()).toBe('a')
  })

  test('an IME-owned shortcut does not synthesize Ctrl on keyup or cancel the draft', () => {
    const d = desktop(false)
    compose(d, ['に'])
    d.fire('keydown', { key: 'Control', code: 'ControlLeft', keyCode: 17, ctrlKey: true, isComposing: true })
    d.fire('keydown', { key: 'Process', code: 'KeyN', keyCode: 229, ctrlKey: true, isComposing: true })
    d.fire('keyup', { key: 'n', code: 'KeyN', keyCode: 78, ctrlKey: true, isComposing: false })
    expect(d.events).toEqual([])
    expect(d.draft()).toBe('に')
    d.compositionEnd('日')
    d.fire('keyup', { key: 'Control', code: 'ControlLeft', keyCode: 17 })
    expect(d.remote()).toBe('日')
    expect(d.keys).toHaveLength(1)
  })

  test('an earlier shortcut with no keyup does not leak a later IME keyup on the same physical key', () => {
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
    expect(d.remote()).toContain('日')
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
})

describe('desktop IME text and the remote caret', () => {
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

  test('a click discards the composition and ignores its late edits', () => {
    const d = desktop()
    d.imeKeyDown()
    d.compositionStart()
    d.input('insertCompositionText', 'に', 'に')
    d.mouseDown()
    expect(d.text()).toBe('')
    d.imeKeyDown()
    d.input('insertCompositionText', 'にほ', 'にほ')
    expect(d.keys).not.toContain(XK_BACKSPACE)
    d.imeKeyDown()
    d.input('insertCompositionText', '日本', '日本')
    d.compositionEnd('日本')
    expect(d.remote()).toBe('')
    expect(d.keys).toEqual([])
  })
})

describe('desktop IME without control', () => {
  test('drops the text and forgets it', () => {
    const d = desktop()
    d.ctx.locked = true
    d.input('insertText', '아', '아')
    expect(d.remote()).toBe('')
    expect(d.text()).toBe('')

    d.imeKeyDown()
    d.compositionStart()
    d.input('insertCompositionText', '아', '아')
    d.compositionEnd('아')
    expect(d.remote()).toBe('')
    expect(d.text()).toBe('')

    d.ctx.locked = false
    d.input('insertText', '나', '나')
    d.mouseDown()
    expect(d.remote()).toBe('나')
  })
})

describe('desktop IME isolation', () => {
  test('cancel on first focus does not backspace into existing text', () => {
    const d = desktop(false, 'old')
    d.compositionStart()
    d.input('insertCompositionText', 'に', 'に')
    d.fire('keydown', { key: 'Backspace', keyCode: 8, isComposing: true })
    d.input('insertCompositionText', '', '')
    d.compositionEnd('')
    expect(d.remote()).toBe('old')
    expect(d.keys).toEqual([])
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

  test('revising a multi-codepoint grapheme sends only the final text', () => {
    const d = desktop(false, 'before')
    d.compositionStart()
    d.input('insertCompositionText', '👍🏽', '👍🏽')
    d.input('insertCompositionText', '👍🏻', '👍🏻')
    d.compositionEnd('👍🏻')
    expect(d.remote()).toBe('before👍🏻')
    expect(d.keys).not.toContain(XK_BACKSPACE)
  })

  test('interrupted composition never replays a committed prefix at a new caret', () => {
    const d = desktop()
    d.compositionStart()
    d.input('insertCompositionText', '前', '前')
    d.compositionEnd('前')
    d.compositionStart()
    d.input('insertCompositionText', 'に', 'に')
    d.mouseDown()
    d.input('insertCompositionText', '日本', '日本')
    d.compositionEnd('日本')
    d.input('insertFromComposition', '日本', '日本')
    expect(d.remote()).toBe('前')
    expect(d.el.value).toBe('')
  })

  test('an edit during loss of control cannot commit after regaining it', () => {
    const d = desktop(false, 'before')
    d.compositionStart()
    d.input('insertCompositionText', 'に', 'に')
    d.ctx.locked = true
    d.ctx.onInputEnabledChanged(false)
    d.ctx.locked = false
    d.compositionEnd('日本')
    expect(d.keys).toEqual([])
    d.input('insertText', '나', '나') // not WebKit: committed insert, no wait
    expect(d.remote()).toBe('before나')
  })

  test('a physical Backspace removes only the pending Safari syllable', () => {
    const d = desktop(true, 'old')
    d.input('insertText', 'ㅎ', 'ㅎ')
    d.key('Backspace', 8)
    expect(d.keys).toEqual([])
    expect(d.remote()).toBe('old')
    d.key('Backspace', 8)
    expect(d.remote()).toBe('ol')
  })

  test('a click during a composition blurs and refocuses the overlay so typing in the new field works', () => {
    const d = desktop()
    d.ctx.overlayFocused = true
    const cancelled = d.el
    let resets = 0
    d.ctx.resetKeyboard = () => resets++
    d.el.blur = () => {
      page.activeElement = page.body
      // This browser delivers compositionend synchronously on blur.
      if (d.el.value) d.compositionEnd(d.el.value)
      d.ctx.onOverlayBlur()
    }
    d.imeKeyDown()
    d.compositionStart()
    d.input('insertCompositionText', 'に', 'に')
    d.mouseDown()
    expect(d.el).not.toBe(cancelled)
    expect(page.activeElement).toBe(d.el)
    expect(d.ctx.overlayFocused).toBe(true)
    expect(resets).toBe(0)
    expect(d.remote()).toBe('')
    expect(d.text()).toBe('')

    // Subsequent typing in the newly clicked field composes and commits cleanly.
    d.imeKeyDown()
    d.compositionStart()
    d.input('insertCompositionText', 'にほんご', 'にほんご')
    d.compositionEnd('に', cancelled) // queued on the previous textarea
    expect(d.draft()).toBe('にほんご')
    expect(d.remote()).toBe('')
    d.compositionEnd('にほんご')
    expect(d.remote()).toBe('にほんご')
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

  test('losing control while holding Backspace does not swallow the next remote keyup', () => {
    const d = desktop(true, 'old')
    d.input('insertText', 'ㅎ', 'ㅎ')
    d.fire('keydown', { key: 'Backspace', keyCode: 8 })
    // Control is lost before keyup arrives.
    d.ctx.locked = true
    d.ctx.onInputEnabledChanged(false)
    d.fire('keyup', { key: 'Backspace', keyCode: 8 })

    d.ctx.locked = false
    d.ctx.onInputEnabledChanged(true)
    const beforeCount = d.events.length
    d.key('Backspace', 8)
    expect(d.events.slice(beforeCount)).toEqual([
      { event: 'keydown', key: XK_BACKSPACE },
      { event: 'keyup', key: XK_BACKSPACE },
    ])
    expect(d.remote()).toBe('ol')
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
    d.compositionEnd('前') // a late end must not consume the new syllable
    expect(d.draft()).toBe('나')
    d.key('Enter', 13)
    expect(d.remote()).toBe('a나\n')
  })

  test('a paste completing after compositionstart leaves the new composition alone', async () => {
    const d = desktop()
    const f = focusStream(d)
    try {
      f.report(textarea)
      d.ctx.clipboard = 'clipboard text'
      d.input('insertText', '가', '가')
      const paste = d.ctx.onPaste({ clipboardData: { getData: () => d.ctx.clipboard } })
      expect(d.remote()).toBe('가')
      d.compositionStart()
      d.input('insertCompositionText', 'に', 'に')
      await paste
      f.report({ ...textarea, rect: { x: 0, y: 10, w: 20, h: 20 } })
      expect(d.ctx.imePreview).toBe('•••')
      expect(d.draft()).toBe('に')
      await f.confirm(textarea)
      d.compositionEnd('日')
      expect(d.remote().endsWith('日')).toBe(true)
    } finally {
      f.stop()
    }
  })

  test('a remote Tab invalidates the cached field before the next draft', () => {
    const d = desktop()
    const keysAtRequest: string[][] = []
    d.ctx.remoteFocus = { running: true, invalidateFocus: () => 1, nextFocusRequest: () => 1 }
    d.ctx.$client.syncFocus = () => keysAtRequest.push(d.events.map((e) => e.event))
    d.key('Tab', 9)
    expect(keysAtRequest).toEqual([['keydown', 'keyup']])
  })

  test('releasing Ctrl before V on a suppressed paste still requests focus sync', () => {
    const d = desktop()
    let syncs = 0
    d.ctx.remoteFocus = { running: true, invalidateFocus: () => 1, nextFocusRequest: () => 1 }
    d.ctx.$client.syncFocus = () => syncs++

    d.fire('keydown', { key: 'Control', code: 'ControlLeft', keyCode: 17, ctrlKey: true })
    d.fire('keydown', { key: 'v', code: 'KeyV', keyCode: 86, ctrlKey: true })
    d.fire('keyup', { key: 'Control', code: 'ControlLeft', keyCode: 17, ctrlKey: false })
    expect(syncs).toBe(0)
    d.fire('keyup', { key: 'v', code: 'KeyV', keyCode: 86, ctrlKey: false })
    expect(syncs).toBe(1)
  })

  function focusStream(d: ReturnType<typeof desktop>, started = true) {
    const source: Pick<EventSource, 'onmessage' | 'onerror' | 'addEventListener' | 'close'> = {
      onmessage: null,
      onerror: null,
      addEventListener() {},
      close() {},
    }
    let sample: RemoteField | null | undefined
    let lastRequest = 0
    d.ctx.$client.syncFocus = (request: number) => (lastRequest = request)
    const focus = new RemoteFocus(
      '/focus',
      () => source,
      () => performance.now(),
      d.ctx.onRemoteFocus,
      async () => sample,
    )
    d.ctx.remoteFocus = focus
    if (started) focus.start()
    return {
      report(field: RemoteField) {
        const data = JSON.stringify({
          focus: field,
          pageFocused: true,
          viewport: { x: 0, y: 0, w: 800, h: 600 },
          fields: [],
        })
        source.onmessage!(new MessageEvent('message', { data }))
      },
      get request() {
        return lastRequest
      },
      async confirm(field: RemoteField | null | undefined, request = lastRequest) {
        sample = field
        await focus.confirmFocus(request)
      },
      stop: () => focus.stop(),
    }
  }

  const textarea = { type: 'textarea', targetId: 'a', seq: 1, unmasked: true }

  test('a snapshot of another field cancels the bound draft before the stream catches up', async () => {
    const d = desktop(false)
    const f = focusStream(d)
    try {
      f.report(textarea)
      d.compositionStart()
      d.input('insertCompositionText', 'に', 'に')
      const oldOverlay = d.el
      await f.confirm({ ...textarea, targetId: 'b' })
      expect(d.draft()).toBe('')
      d.compositionEnd('日', oldOverlay)
      expect(d.remote()).toBe('')
    } finally {
      f.stop()
    }
  })

  test('a missing sample leaves the draft masked; an observed blur cancels it', async () => {
    const d = desktop(false)
    const f = focusStream(d)
    try {
      f.report(textarea)
      d.compositionStart()
      d.input('insertCompositionText', 'に', 'に')
      await f.confirm(undefined)
      expect(d.ctx.imePreview).toBe('•••')
      d.compositionEnd('日')
      d.compositionStart()
      d.input('insertCompositionText', 'ほん', 'ほん')
      await f.confirm(null)
      d.compositionEnd('本')
      expect(d.remote()).toBe('日')
    } finally {
      f.stop()
    }
  })

  test('every native draft requires a fresh unmasked snapshot', async () => {
    const d = desktop(false)
    const f = focusStream(d)
    try {
      f.report(textarea)
      d.compositionStart()
      d.input('insertCompositionText', '甲', '甲')
      const first = f.request
      await f.confirm(textarea)
      expect(d.ctx.imePreview).toBe('甲')
      d.compositionEnd('甲')
      // The page enabled CSS masking but its stream report has not arrived.
      d.compositionStart()
      d.input('insertCompositionText', '乙', '乙')
      expect(f.request).not.toBe(first)
      expect(d.ctx.imePreview).toBe('•••')
      await f.confirm(textarea, first)
      expect(d.ctx.imePreview).toBe('•••')
      await f.confirm({ ...textarea, unmasked: false })
      expect(d.draft()).toBe('')
      d.compositionEnd('乙')
      expect(d.remote()).toBe('甲')
    } finally {
      f.stop()
    }
  })

  test('each eventless WebKit syllable requires its own preview check', async () => {
    const d = desktop(true)
    const f = focusStream(d)
    try {
      f.report(textarea)
      d.input('insertText', '가', '가')
      await f.confirm(textarea)
      expect(d.ctx.imePreview).toBe('가')
      d.input('insertText', '나', '가나')
      expect(d.ctx.imePreview).toBe('•••')
      await f.confirm({ ...textarea, unmasked: false })
      expect(d.draft()).toBe('')
      d.ctx.finishDesktopIme(true)
      expect(d.remote()).toBe('가')
    } finally {
      f.stop()
    }
  })

  test('a draft started after Tab survives a snapshot ahead of the stream', async () => {
    const d = desktop(false)
    const f = focusStream(d)
    try {
      f.report(textarea)
      d.key('Tab', 9)
      d.compositionStart()
      d.input('insertCompositionText', '丙', '丙')
      f.report(textarea) // queued before Tab
      const next = { ...textarea, targetId: 'b', seq: 2 }
      await f.confirm(next)
      f.report(next)
      expect(d.draft()).toBe('丙')
      expect(d.ctx.imePreview).toBe('•••')
      d.compositionEnd('丙')
      expect(d.keys).toEqual([0xff09, textInput.charToKeysym('丙')])
    } finally {
      f.stop()
    }
  })

  test('Escape, F6, and Alt navigation invalidate focus before the next draft', async () => {
    const d = desktop(false)
    const f = focusStream(d)
    try {
      f.report(textarea)
      d.key('Escape', 27)
      expect(d.ctx.desktopField).toBeNull()
      expect(f.request).toBeGreaterThan(0)
      await f.confirm(textarea)
      expect(d.ctx.desktopField).toEqual(textarea)

      const beforeF6 = f.request
      d.key('F6', 117)
      expect(d.ctx.desktopField).toBeNull()
      expect(f.request).toBeGreaterThan(beforeF6)
      await f.confirm(textarea)
      expect(d.ctx.desktopField).toEqual(textarea)

      const beforeAlt = f.request
      d.fire('keydown', { key: 'Alt', keyCode: 18, altKey: true })
      d.fire('keydown', { key: 'd', keyCode: 68, altKey: true })
      d.fire('keyup', { key: 'd', keyCode: 68, altKey: true })
      d.fire('keyup', { key: 'Alt', keyCode: 18 })
      expect(d.ctx.desktopField).toBeNull()
      expect(f.request).toBeGreaterThan(beforeAlt)
    } finally {
      f.stop()
    }
  })

  test('losing control clears tracked hardware, IME, and Guacamole key state', () => {
    const d = desktop(false)
    d.fire('keydown', { key: 'Shift', code: 'ShiftLeft', keyCode: 16 })
    d.compositionStart()
    d.fire('keydown', { key: 'Process', code: 'KeyA', keyCode: 229, isComposing: true })
    d.input('insertCompositionText', 'あ', 'あ')
    d.ctx.locked = true
    d.ctx.onInputEnabledChanged(false)
    expect(d.ctx.hardwareKeysDown.size).toBe(0)
    expect(d.ctx.imeKeysDown.size).toBe(0)

    d.ctx.locked = false
    d.ctx.onInputEnabledChanged(true)
    const before = d.events.length
    d.fire('keydown', { key: 'Shift', code: 'ShiftLeft', keyCode: 16 })
    expect(d.events.slice(before)).toEqual([{ event: 'keydown', key: 0xffe1 }])
  })

  test('mouse release outside the overlay or losing control does not wedge focus sync', async () => {
    const d = desktop(false)
    const f = focusStream(d)
    d.ctx.$accessor = { remote: { syncKeyboardModifierState: () => {} } }
    d.ctx.syncClipboard = () => {}
    try {
      f.report(textarea)
      // Drag-select past the overlay edge and release on window.
      d.mouseDown()
      const beforeWinUp = f.request
      d.ctx.onWindowMouseUp({ button: 0 })
      expect(d.ctx.pressedMouseButtons.size).toBe(0)
      expect(f.request).toBeGreaterThan(beforeWinUp)
      expect(d.events.at(-1)).toEqual({ event: 'mouseup', key: 1 })

      // Release outside a cross-origin iframe and move back in with no buttons held.
      d.mouseDown()
      const beforeEnter = f.request
      d.ctx.onMouseEnter({ buttons: 0, getModifierState: () => false })
      expect(d.ctx.pressedMouseButtons.size).toBe(0)
      expect(f.request).toBeGreaterThan(beforeEnter)

      // Losing control while a mouse button is held clears local state cleanly.
      d.mouseDown()
      d.ctx.locked = true
      d.ctx.onInputEnabledChanged(false)
      expect(d.ctx.pressedMouseButtons.size).toBe(0)
      d.ctx.locked = false
      d.ctx.onInputEnabledChanged(true)
      const beforeAfterUnlock = f.request
      expect(d.ctx.requestFocusSync()).toBe(true)
      expect(f.request).toBeGreaterThan(beforeAfterUnlock)
    } finally {
      f.stop()
    }
  })

  test('resetKeyboard clears held focus keys without requesting a sync', () => {
    const d = desktop(false)
    const f = focusStream(d)
    try {
      f.report(textarea)
      d.fire('keydown', { key: 'Control', keyCode: 17, ctrlKey: true })
      expect(d.ctx.focusKeysDown.size).toBe(1)
      const beforeReset = f.request
      d.ctx.resetKeyboard()
      expect(d.ctx.focusKeysDown.size).toBe(0)
      expect(f.request).toBe(beforeReset)
      expect(d.ctx.requestFocusSync()).toBe(true)
      expect(f.request).toBeGreaterThan(beforeReset)
    } finally {
      f.stop()
    }
  })

  test('a click before the focus stream opens masks only the draft that opens it', async () => {
    const d = desktop(false)
    const f = focusStream(d, false)
    d.ctx.overlayFocused = true
    try {
      d.mouseDown()
      d.ctx.onMouseUp({ button: 0 })
      expect(f.request).toBe(0)
      d.compositionStart()
      d.input('insertCompositionText', '甲', '甲')
      d.ctx.updateFocusStream()
      f.report(textarea)
      expect(f.request).not.toBe(0)
      await f.confirm(textarea)
      expect(d.ctx.imePreview).toBe('•••')
      d.compositionEnd('甲')
      d.compositionStart()
      d.input('insertCompositionText', '乙', '乙')
      await f.confirm(textarea)
      expect(d.ctx.imePreview).toBe('乙')
      d.compositionEnd('乙')
      expect(d.remote()).toBe('甲乙')
    } finally {
      f.stop()
    }
  })

  test('a focus sync sent after a held button release clears focusSyncDue without re-requesting on confirm', async () => {
    const d = desktop(false)
    const f = focusStream(d, false)
    d.ctx.overlayFocused = true
    try {
      d.compositionStart()
      d.input('insertCompositionText', '甲', '甲')
      d.ctx.updateFocusStream()
      d.ctx.pressedMouseButtons.add(1)
      f.report(textarea)
      expect(f.request).toBe(0)

      d.ctx.onMouseUp({ button: 0 })
      const firstRequest = f.request
      expect(firstRequest).toBeGreaterThan(0)
      await f.confirm(textarea)
      expect(f.request).toBe(firstRequest)
      expect(d.ctx.remoteFocus.previewField).toEqual(textarea)
    } finally {
      f.stop()
    }
  })

  test('a click during composition does not synchronously refocus the retiring textarea before replacement', () => {
    const d = desktop(false)
    const retiring = d.el
    let retiringFocuses = 0
    const origFocus = retiring.focus.bind(retiring)
    retiring.focus = () => {
      retiringFocuses++
      origFocus()
    }
    const ticks: (() => void)[] = []
    d.ctx.$nextTick = (fn: () => void) => ticks.push(fn)

    d.compositionStart()
    d.input('insertCompositionText', 'に', 'に')
    d.mouseDown()
    expect(retiringFocuses).toBe(0)
    expect(page.activeElement).toBe(page.body)

    const replacement = {
      value: '',
      focus() {
        page.activeElement = this
      },
      blur() {
        page.activeElement = page.body
      },
    }
    d.ctx._overlay = replacement
    for (const tick of ticks) tick()
    expect(page.activeElement).toBe(replacement)
    expect(d.ctx.overlayFocused).toBe(true)
  })

  test('field changes never reveal or commit the previous draft', async () => {
    const { data, methods, computed } = Component(Video).options
    let rendered = ''
    const sent: string[] = []
    const vm = new Vue({
      data,
      methods,
      computed: { ...computed, inputEnabled: () => true, is_touch_device: () => false },
      render(h) {
        rendered = this.desktopDraft ? this.imePreview : ''
        return h('span', rendered)
      },
    }).$mount()
    Object.defineProperty(vm, '_overlay', { value: { value: '', blur() {}, focus() {} } })
    jest.useFakeTimers()
    try {
      const source: Pick<EventSource, 'onmessage' | 'onerror' | 'addEventListener' | 'close'> = {
        onmessage: null,
        onerror: null,
        addEventListener: () => {},
        close: () => {},
      }
      let sample: RemoteField | null = null
      let request = 0
      Object.defineProperty(vm, '$client', { value: { syncFocus: (id: number) => (request = id) } })
      vm.remoteFocus = new RemoteFocus(
        '/focus',
        () => source,
        () => performance.now(),
        (s, field) => vm.onRemoteFocus(s, field),
        async () => sample,
      )
      vm.remoteFocus.start()
      vm.desktopIme = new DesktopIme((text) => sent.push(text), true, vm.requestFocusSync)
      const compose = (text: string) => {
        vm.onCompositionStart({ target: vm._overlay })
        vm._overlay.value = text
        vm.onOverlayInput({ target: vm._overlay, inputType: 'insertCompositionText', data: text })
      }
      const report = async (focus: RemoteField | null, pageFocused = true) => {
        const data = JSON.stringify({ focus, viewport: { x: 0, y: 0, w: 800, h: 600 }, pageFocused, fields: [] })
        source.onmessage!(new MessageEvent('message', { data }))
        await Vue.nextTick()
      }
      const plain = { type: 'textarea', targetId: 'field-a', seq: 1, unmasked: true }
      const confirm = async (field: RemoteField) => {
        sample = field
        await vm.remoteFocus.confirmFocus(request)
        await Vue.nextTick()
      }
      compose('あ')
      await Vue.nextTick()
      expect(rendered).toBe('•••')
      await report(plain)
      await confirm(plain) // a draft begun before confirmation stays masked
      expect(rendered).toBe('•••')
      vm.onCompositionEnd({ target: vm._overlay, data: 'あ' })
      expect(sent).toEqual(['あ'])

      for (const sensitive of [
        { type: 'password' },
        { type: 'text', unmasked: false },
        { type: 'text' },
        { type: 'text', autocomplete: 'one-time-code' },
        { type: 'text', inputMode: 'numeric' },
      ]) {
        const field = { ...sensitive, targetId: 'field-b', seq: 2 }
        await report(field)
        compose('あ')
        await confirm(field)
        await Vue.nextTick()
        expect(rendered).toBe('•••')
        await report(plain)
        expect(rendered).toBe('')
        vm.onCompositionEnd({ target: vm._overlay, data: 'あ' })
        expect(sent).toEqual(['あ'])
      }

      compose('い')
      await confirm(plain)
      await report({ ...plain, rect: { x: 0, y: 50, w: 20, h: 20 } })
      expect(rendered).toBe('い') // scrolling is not a new destination
      await report({ ...plain, targetId: 'same-looking-field-in-another-frame' })
      expect(rendered).toBe('')
      vm.onCompositionEnd({ target: vm._overlay, data: 'い' })
      expect(sent).toEqual(['あ'])

      await report(plain)
      compose('う')
      await report({ ...plain, seq: 3 }) // away and back between reports
      expect(rendered).toBe('')
      vm.onCompositionEnd({ target: vm._overlay, data: 'う' })
      expect(sent).toEqual(['あ'])
      compose('う')
      jest.advanceTimersByTime(STREAM_STALE_MS)
      await Vue.nextTick()
      expect(rendered).toBe('')
      await report(plain)
      vm.onCompositionEnd({ target: vm._overlay, data: 'う' })
      expect(sent).toEqual(['あ'])

      compose('え')
      await report({ ...plain, type: 'password', seq: 3 }) // same element became sensitive
      expect(rendered).toBe('')
      vm.onCompositionEnd({ target: vm._overlay, data: 'え' })
      expect(sent).toEqual(['あ'])

      vm._overlay.value = '아'
      vm.onOverlayInput({ target: vm._overlay, inputType: 'insertText', data: '아' })
      await report(null, false)
      vm.finishDesktopIme(true)
      expect(sent).toEqual(['あ']) // eventless WebKit syllable also discarded

      await report(plain)
      compose('え')
      source.onerror!(new Event('error'))
      await Vue.nextTick()
      expect(rendered).toBe('')
      vm.onCompositionEnd({ target: vm._overlay, data: 'え' })
      expect(sent).toEqual(['あ'])
    } finally {
      vm.remoteFocus?.stop()
      jest.useRealTimers()
      vm.$destroy()
    }
  })
})
