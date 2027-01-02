import { useEffect, useRef } from 'react'

const isTyping = (target: EventTarget | null) =>
  Boolean(
    (target as HTMLElement | null)?.closest(
      'input, textarea, select, [contenteditable="true"], .cm-editor',
    ),
  )

/** Text that is selected on the page is what Ctrl+C means then. */
const hasText = () => Boolean(window.getSelection()?.toString())

export interface Shortcuts {
  save: () => void
  undo: () => void
  redo: () => void
  remove: () => void
  duplicate: () => void
  copy: () => void
  paste: () => void
  selectAll: () => void
  clear: () => void
}

/** The editor's keyboard. Nothing but saving works while a dialog is open or somebody types. */
export function useShortcuts(actions: Shortcuts) {
  const now = useRef(actions)
  now.current = actions
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const mod = e.metaKey || e.ctrlKey
      const key = e.key.toLowerCase()
      const take = (act: () => void) => (e.preventDefault(), act())
      if (mod && key === 's') return take(now.current.save)
      if (isTyping(e.target) || document.querySelector('[role="dialog"]')) return
      if (mod && key === 'z') return take(e.shiftKey ? now.current.redo : now.current.undo)
      if (mod && key === 'y') return take(now.current.redo)
      if (mod && key === 'a') return take(now.current.selectAll)
      if (mod && key === 'c' && !hasText()) return now.current.copy()
      if (mod && key === 'v') return now.current.paste()
      if (mod || e.altKey) return
      if (key === 'delete' || key === 'backspace') return take(now.current.remove)
      if (key === 'd') return take(now.current.duplicate)
      if (key === 'escape') now.current.clear()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [])
}
