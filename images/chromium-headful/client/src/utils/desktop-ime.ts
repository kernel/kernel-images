import { sameFocus, type RemoteField } from './remote-focus'

// Only committed text goes to the remote. A receiver can truncate, transform
// or reject a key, so an IME revision must never undo a key with Backspace.
export class DesktopIme {
  composing = false
  private target: RemoteField | null = null
  // UTF-16 offset of the editable tail in WebKit's textarea.
  private committed = 0
  pending = ''

  constructor(private type: (text: string) => void, private webkitKorean: boolean) {}

  focusChanged(observed: RemoteField | null, bindable: RemoteField | null) {
    if (!this.composing && !this.pending) return false
    if (!this.target) this.target = bindable
    return !!this.target && !sameFocus(this.target, observed)
  }

  // Nothing is known of the remote's focus, so the draft binds again later.
  unbind() {
    this.target = null
  }

  // field is read after any pending text is typed, which holds off binding.
  start(field: () => RemoteField | null) {
    // A composition still open here never reported its end, so its text is unknown.
    this.finish(!this.composing)
    this.composing = true
    this.target = field()
  }

  end(data: string) {
    if (!this.composing) return false
    this.finish(false)
    if (data) this.type(data)
    return true
  }

  // Return true if the caller may clear the textarea. Never change its value
  // while the browser owns a composition or an in-place syllable replacement.
  input(kind: string, data: string | null, value: string, field: () => RemoteField | null) {
    if (this.composing) {
      this.pending = data || ''
      return false
    }
    // Some browsers deliver the final composition input *after* compositionend.
    if (kind.includes('Composition')) return true
    // A trailing input notification can describe the commit even though
    // compositionend already consumed and cleared the textarea.
    if (!value && kind === 'insertText') {
      this.finish(false)
      return true
    }
    const tail = value.slice(this.committed)
    if (kind === 'insertText' || kind === 'insertReplacementText') {
      // Safari Korean has no composition events. A new insertion commits
      // the previous syllable; replacements only edit the still-local tail.
      if (kind === 'insertReplacementText' && !this.pending) return true
      if (kind === 'insertText') {
        if (this.pending && data && tail !== data) this.type(this.pending)
        this.pending = data || tail
        this.committed = Math.max(0, value.length - this.pending.length)
      } else {
        this.pending = tail
      }
      if (this.webkitKorean && /\p{Script=Hangul}$/u.test(this.pending)) {
        if (kind === 'insertText') this.target = field()
        return false
      }
      this.finish(true)
      return true
    }
    if (kind === 'insertLineBreak' || kind === 'insertParagraph') {
      this.finish(true)
      this.type('\n')
      return true
    }
    if (kind.startsWith('delete')) {
      this.pending = tail
      if (tail) return false
    }
    this.finish(false)
    return true
  }

  // An ordinary key, a click or a blur ends the draft at the old caret, as a
  // browser commits a composition whose field loses the caret. The caller
  // retires the textarea of a native composition, so its eventual
  // compositionend cannot type the text again at the new caret.
  finish(commit: boolean) {
    const text = this.pending
    this.composing = false
    this.target = null
    this.pending = ''
    this.committed = 0
    if (commit && text) this.type(text)
  }

  get pendingSyllable() {
    return !this.composing && !!this.pending
  }
}
