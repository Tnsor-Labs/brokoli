import { useEffect, useState } from 'react'

/** `value` once it has not changed for `ms`, so that a word typed into a search is one request. Emptied, it is empty at once. */
export function useSettled(value: string, ms = 200): string {
  const [settled, setSettled] = useState(value)
  useEffect(() => {
    const timer = setTimeout(() => setSettled(value), value ? ms : 0)
    return () => clearTimeout(timer)
  }, [value, ms])
  return value && settled
}
