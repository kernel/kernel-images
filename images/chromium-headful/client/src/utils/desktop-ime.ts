import { canPreviewField, sameFocus, type RemoteField } from './remote-focus'

// Only committed text goes to the remote. A receiver can truncate, transform
// or reject a key, so an IME revision must never undo a key with Backspace.
export class DesktopIme {
  composing = false
  private target: RemoteField | null = null
  private previewEligible = false
  // UTF-16 offset of the editable tail in WebKit's textarea.
  private committed = 0
  pending = ''

  constructor(
    private type: (text: string) => void,
    private webkitKorean: boolean,
    private requestFocusSync: () => boolean,
  ) {}

  private bind(field: RemoteField | null) {
    this.target = field
    // A previous sample cannot authorize this draft, even on the same element.
    const requested = this.requestFocusSync()
    this.previewEligible = requested && !!field?.targetId && canPreviewField(field)
  }

  preview(confirmed: RemoteField | null) {
    return this.previewEligible && confirmed && sameFocus(confirmed, this.target) ? this.pending : '•••'
  }

  // The first late report can bind a masked draft, but cannot prove where
  // it started. Never unmask that draft. Geometry changes don't move focus.
  focusChanged(observed: RemoteField | null, bindable: RemoteField | null) {
    if (!this.composing && !this.pending) return false
    if (!this.target) {
      this.target = bindable
      return false
    }
    return !sameFocus(this.target, observed)
  }

  start(field: RemoteField | null) {
    this.finish(true)
    this.composing = true
    this.bind(field)
  }

  end(data: string) {
    if (!this.composing) return false
    this.finish(false)
    if (data) this.type(data)
    return true
  }

  // Return true if the caller may clear the textarea. Never change its value
  // while the browser owns a composition or an in-place syllable replacement.
  input(kind: string, data: string | null, value: string, field: RemoteField | null) {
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
        if (kind === 'insertText') this.bind(field)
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

  // An ordinary key or a click ends an eventless syllable at the old caret.
  // A native composition interrupted by a caret/control change is discarded,
  // including its eventual compositionend at the new caret.
  finish(commit: boolean) {
    const native = this.composing
    const text = this.pending
    this.composing = false
    this.target = null
    this.previewEligible = false
    this.pending = ''
    this.committed = 0
    if (!native && commit && text) this.type(text)
  }

  get pendingSyllable() {
    return !this.composing && !!this.pending
  }
}
