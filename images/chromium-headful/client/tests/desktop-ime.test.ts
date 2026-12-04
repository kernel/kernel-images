import { describe, expect, test } from 'bun:test'
import { readFileSync } from 'node:fs'
import { runInNewContext } from 'node:vm'
import ts from 'typescript'
import { parseComponent } from 'vue-template-compiler'
import createKeyboard from '../src/utils/guacamole-keyboard'
import { TextInput, XK_BACKSPACE, XK_RETURN } from '../src/utils/text-input'
import { isModifier } from '../src/utils/typed-text'
import * as textInput from '../src/utils/text-input'
import { DesktopIme } from '../src/utils/desktop-ime'

// Load the real component methods without mounting its media player or child components.
const script = parseComponent(readFileSync(new URL('../src/components/video.vue', import.meta.url), 'utf8')).script!
  .content
const compiled = ts.transpileModule(script, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2020, experimentalDecorators: true },
}).outputText

function videoComponent() {
  const exports: { default?: { prototype: Record<string, any> } } = {}
  const noDecorator = () => () => undefined
  runInNewContext(compiled, {
    exports,
    require: (name: string) => {
      if (name === 'vue-property-decorator') {
        return {
          Vue: class {},
          Component: () => (type: unknown) => type,
          Ref: noDecorator,
          Watch: noDecorator,
          Prop: noDecorator,
        }
      }
      if (name === '~/utils/text-input') return textInput
      if (name === '~/utils/typed-text') return { isModifier }
      return {}
    },
    window: { setTimeout: () => 0 },
  })
  return exports.default!.prototype
}

const XK_LEFT = 0xff51

// The live view in a desktop browser, as far as typing goes: the overlay
// textarea, the Guacamole keyboard listening on it, and the remote field the
// keys reach. Events are the ones the browser fires for a hardware keyboard and
// for an IME; the browser applies an edit to the overlay before its input event.
function desktop(webkitKorean = true, initial = '', maxLength = Infinity) {
  const proto = videoComponent()

  // the remote field: its text and caret
  let before = initial
  let after = ''
  const keys: number[] = []
  const remoteKey = (event: string, key: number) => {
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
  const el = {
    value: '',
    setSelectionRange: () => {},
    focus: () => {},
    addEventListener: (type: string, fn: (e: unknown) => void) => (listeners[type] ||= []).push(fn),
  }
  const ctx: Record<string, any> = {
    is_touch_device: false,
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
  for (const name of ['desktopDraft', 'imePreview', 'focusLive', 'inputEnabled']) {
    Object.defineProperty(ctx, name, { get: () => Object.getOwnPropertyDescriptor(proto, name)!.get!.call(ctx) })
  }
  for (const name of Object.getOwnPropertyNames(proto)) {
    const descriptor = Object.getOwnPropertyDescriptor(proto, name)!
    if (typeof descriptor.value === 'function' && name !== 'constructor' && !(name in ctx)) {
      ctx[name] = descriptor.value.bind(ctx)
    }
  }
  ctx.textInput = new TextInput(remoteKey, () => false)
  ctx.desktopIme = new DesktopIme((text) => ctx.textInput.type(text), webkitKorean)
  ctx.listenToKeyboard()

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
    if (type === 'keydown') ctx.onComposingKeyDown(e)
    if (stopped) return prevented
    for (const fn of listeners[type] || []) fn(e)
    if (type === 'keydown' || type === 'keyup') ctx.onOverlayKey(e)
    return prevented
  }
  // The actual textarea value after the edit. Desktop has no sentinel.
  const input = (inputType: string, data: string | null, text: string) => {
    el.value = text
    ctx.onOverlayInput({ inputType, data })
  }
  const text = () => el.value
  const mouseDown = () => ctx.onMouseDown({ button: 0 })
  // Deliberately no initial mouseDown: desktop can focus on hover or Tab.

  return {
    ctx,
    el,
    keys,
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
    compositionStart: () => ctx.onCompositionStart(),
    compositionEnd: (data: string) => ctx.onCompositionEnd({ data }),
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

  test('a click during a composition leaves the composition open and deletes nothing typed before it', () => {
    const d = desktop()
    d.imeKeyDown()
    d.compositionStart()
    d.input('insertCompositionText', 'に', 'に')
    d.mouseDown()
    // setting the overlay's text would end the composition
    expect(d.text()).toBe('に')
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

  test('preedit preview is masked for unknown or sensitive destinations', () => {
    const d = desktop()
    d.compositionStart()
    d.input('insertCompositionText', 'あ', 'あ')
    expect(d.ctx.imePreview).toBe('•••')
    const state = { focus: { type: 'password' } }
    d.ctx.remoteFocus = { live: true, state }
    expect(d.ctx.imePreview).toBe('•••')
    state.focus.type = 'textarea'
    expect(d.ctx.imePreview).toBe('あ')
    expect(d.keys).toEqual([])
  })
})
