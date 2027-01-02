import { useEffect, useRef, type KeyboardEvent } from 'react'
import { shortId, type Run } from '@brokoli/api'
import { Button, cx, formatDateTime, formatDuration, statusMeta } from '@brokoli/ui'
import { isActive, runDuration } from './model'

/*
 * The runs of a pipeline at a glance, the newest on the right: a bar is as high as the run took
 * long, and has the colour of how it ended. Left and right go from one run to the next.
 */
export function RunStrip({
  runs,
  selected,
  now,
  onSelect,
  older,
}: {
  /** The newest first, as the server sends them. */
  runs: Run[]
  selected: string | null
  now: number
  onSelect: (id: string) => void
  older?: { load: () => void; loading: boolean }
}) {
  const list = useRef<HTMLDivElement>(null)
  const inTime = [...runs].reverse()
  const took = (r: Run) => runDuration(r, now) ?? 0
  const longest = Math.max(1, ...inTime.map(took))

  // Only sideways: the page itself does not move.
  useEffect(() => {
    const box = list.current
    const bar = box?.querySelector<HTMLElement>('[aria-selected="true"]')
    if (box && bar) box.scrollLeft = bar.offsetLeft - box.clientWidth + bar.offsetWidth + 40
  }, [selected])

  const onKeyDown = (e: KeyboardEvent) => {
    const step = e.key === 'ArrowLeft' ? -1 : e.key === 'ArrowRight' ? 1 : 0
    const next = step && inTime[inTime.findIndex((r) => r.id === selected) + step]
    if (!next) return
    e.preventDefault()
    onSelect(next.id)
    list.current?.querySelector<HTMLElement>(`[data-run="${next.id}"]`)?.focus()
  }

  return (
    <div className="rn-strip">
      {older && (
        <Button size="sm" variant="ghost" onClick={older.load} loading={older.loading}>
          Older
        </Button>
      )}
      <div ref={list} className="rn-strip-bars" role="listbox" aria-label="Runs" aria-orientation="horizontal" onKeyDown={onKeyDown}>
        {inTime.map((r) => {
          const meta = statusMeta(r.status)
          const says = `${formatDateTime(r.started_at)}, ${meta.label.toLowerCase()}, ${formatDuration(took(r))}`
          return (
            <button
              key={r.id}
              type="button"
              role="option"
              data-run={r.id}
              aria-selected={r.id === selected}
              aria-label={`Run ${shortId(r.id)}: ${says}`}
              title={says}
              tabIndex={r.id === selected ? 0 : -1}
              className={cx(`bk-tone-${meta.tone}`, isActive(r.status) && 'is-live')}
              onClick={() => onSelect(r.id)}
            >
              {/* The root keeps a short run visible next to one that took a hundred times as long. */}
              <i style={{ height: `${Math.max(12, Math.sqrt(took(r) / longest) * 100)}%` }} />
            </button>
          )
        })}
      </div>
    </div>
  )
}
