// Only committed text goes to the remote. A receiver can truncate, transform
// or reject a key, so an IME revision must never undo a key with Backspace.
export class DesktopIme {
  private phase: 'idle' | 'composing' | 'interrupted' = 'idle'
  // UTF-16 offset of the editable tail in WebKit's textarea.
  private committed = 0
  pending = ''

  constructor(private type: (text: string) => void, private webkitKorean: boolean) {}

  start(enabled: boolean) {
    this.finish(enabled)
    this.phase = enabled ? 'composing' : 'interrupted'
  }

  end(data: string) {
    const commit = this.phase === 'composing'
    this.phase = 'idle'
    this.finish(false)
    if (commit && data) this.type(data)
  }

  // Return true if the caller may clear the textarea. Never change its value
  // while the browser owns a composition or an in-place syllable replacement.
  input(kind: string, data: string | null, value: string) {
    if (this.phase !== 'idle') {
      if (this.phase === 'composing') this.pending = data || ''
      return false
    }
    // Some browsers deliver the final composition input *after* compositionend.
    if (kind.includes('Composition')) return true
    // A trailing input notification can describe the commit even though
    // compositionend already consumed and cleared the textarea.
    if (!value && kind === 'insertText') return this.finish(false)
    const tail = value.slice(this.committed)
    if (kind === 'insertText' || kind === 'insertReplacementText') {
      // Safari Korean has no composition events. A new insertion commits
      // the previous syllable; replacements only edit the still-local tail.
      if (kind === 'insertReplacementText' && !this.pending) return true
      if (kind === 'insertText' && data && tail === this.pending + data) {
        if (this.pending) this.type(this.pending)
        this.committed += this.pending.length
        this.pending = data
      } else if (kind === 'insertText') {
        // A new insertion describes exactly what was inserted; don't replay
        // unrelated content still in the textarea.
        this.pending = data ?? tail
        this.committed = Math.max(0, value.length - this.pending.length)
      } else {
        this.pending = tail
      }
      if (this.webkitKorean && /\p{Script=Hangul}$/u.test(this.pending)) return false
      return this.finish(true)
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
    return this.finish(false)
  }

  // An ordinary key or a click ends an eventless syllable at the old caret.
  // A native composition interrupted by a caret/control change is discarded,
  // including its eventual compositionend at the new caret.
  finish(commit: boolean) {
    if (this.phase !== 'idle') {
      this.phase = 'interrupted'
      this.pending = ''
      return false
    }
    const text = this.pending
    this.pending = ''
    this.committed = 0
    if (commit && text) this.type(text)
    return true
  }

  get pendingSyllable() {
    return this.phase === 'idle' && !!this.pending
  }
}
