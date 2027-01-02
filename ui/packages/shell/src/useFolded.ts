import { useEffect, useState } from 'react'

const KEY = 'brokoli-sidebar'
const PHONE = '(max-width: 640px)'
const NARROW = '(max-width: 900px)'

function read(): boolean {
  try {
    return Boolean(
      (JSON.parse(localStorage.getItem(KEY) ?? '{}') as { collapsed?: boolean }).collapsed,
    )
  } catch {
    return false
  }
}

function useMedia(query: string): boolean {
  const [matches, setMatches] = useState(() => window.matchMedia?.(query).matches ?? false)
  useEffect(() => {
    const media = window.matchMedia?.(query)
    if (!media) return
    const onChange = () => setMatches(media.matches)
    onChange()
    media.addEventListener('change', onChange)
    return () => media.removeEventListener('change', onChange)
  }, [query])
  return matches
}

/*
 * Whether the side menu is folded to its icons. A person's choice is kept. A page that needs the
 * width (`forPage`) and a narrow window fold it without touching that choice, and there the button
 * opens it only for now. On a phone the menu is a row at the top, and nothing folds.
 */
export function useFolded(forPage: boolean): {
  folded: boolean
  phone: boolean
  canToggle: boolean
  toggle: () => void
} {
  const [chosen, setChosen] = useState(read)
  const [opened, setOpened] = useState(false)
  const phone = useMedia(PHONE)
  const narrow = useMedia(NARROW)
  useEffect(() => setOpened(false), [forPage])
  const toggle = () => {
    if (forPage && !chosen) return setOpened((v) => !v)
    setChosen(!chosen)
    setOpened(false)
    try {
      localStorage.setItem(KEY, JSON.stringify({ collapsed: !chosen }))
    } catch {
      /* Without storage the choice lasts until the page is loaded again. */
    }
  }
  return {
    phone,
    folded: !phone && (narrow || chosen || (forPage && !opened)),
    // In a narrow window there is no room for it open.
    canToggle: !phone && !narrow,
    toggle,
  }
}
