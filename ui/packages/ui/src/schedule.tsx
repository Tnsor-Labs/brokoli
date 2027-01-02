import type { ReactNode } from 'react'
import { cx } from './cx'
import { Spinner } from './primitives'

/** What the server says of a schedule someone wrote. */
type Said = { valid: true; cron: string; description: string; timezone: string; next: string[] } | { valid: false; error: string; suggestion?: string }

export function browserTimeZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'
  } catch {
    return 'UTC'
  }
}

/** The time zones this browser knows: UTC first, with its own and the current one in any case. */
export function timeZones(current?: string): string[] {
  let known: string[] = []
  try {
    known = (Intl as unknown as { supportedValuesOf?: (k: string) => string[] }).supportedValuesOf?.('timeZone') ?? []
  } catch {
    // An older browser, which still knows its own.
  }
  return [...new Set(['UTC', ...known, browserTimeZone(), ...(current ? [current] : [])])]
}

function formatNext(iso: string, timeZone: string) {
  try {
    return new Intl.DateTimeFormat(undefined, { weekday: 'short', day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit', timeZone }).format(new Date(iso))
  } catch {
    return iso
  }
}

/** A schedule as the server understood it, with the next times, or why it did not. */
export function ScheduleEcho({
  said,
  onSuggestion,
  children,
}: {
  /** Nothing while it is being asked. */
  said: Said | null | undefined
  onSuggestion?: (text: string) => void
  /** What else there is to say below it. */
  children?: ReactNode
}) {
  const zone = said?.valid ? said.timezone || 'UTC' : ''
  return (
    <div className={cx('bk-schedule-echo', said && !said.valid && 'is-invalid')} aria-live="polite">
      {!said ? (
        <span className="bk-schedule-checking">
          <Spinner size="sm" /> Checking
        </span>
      ) : said.valid ? (
        <>
          <strong>
            {said.description || 'Custom schedule'} <span className="bk-muted">({zone})</span>
          </strong>
          <code>{said.cron}</code>
          {said.next.length > 0 && <span>Next: {said.next.map((n) => formatNext(n, zone)).join(' · ')}</span>}
        </>
      ) : (
        <>
          <strong>Not a schedule the server accepts</strong>
          <span>{said.error}</span>
          {said.suggestion && onSuggestion && (
            <button type="button" className="bk-link" onClick={() => onSuggestion(said.suggestion!)}>
              Use "{said.suggestion}"
            </button>
          )}
        </>
      )}
      {said && children}
    </div>
  )
}
