import { cx, formatDuration, statusMeta } from '@brokoli/ui'
import { attemptSpan, type Row, type Window } from './fullTimeline'
import { isActive } from './model'
import { type Stat, pct, offset } from './timelineWords'

export function Bars({ row, win, now, live, stat }: { row: Row; win: Window; now: number; live: boolean; stat?: Stat }) {
  const last = row.attempts.length - 1
  const primary = row.attempts[last]
  const primarySpan = primary ? attemptSpan(primary, now) : null
  const mark = (ms: number) => primarySpan && ms > 0 && primarySpan.start - win.origin + ms <= win.total
  return (
    <span className="bk-gantt-track">
      {row.attempts.map((a, i) => {
        const s = attemptSpan(a, now)
        if (!s) return null
        const meta = statusMeta(a.status)
        return (
          <i
            key={a.id || i}
            className={cx('bk-gantt-bar', `bk-tone-${meta.tone}`, i < last && 'is-earlier', i === last && isActive(a.status) && 'is-live')}
            style={{ left: pct(s.start - win.origin, win.total), width: pct(s.duration, win.total) }}
            title={`Attempt ${(a.attempt ?? i) + 1}: ${meta.label}, ${formatDuration(s.duration)}, started at ${offset(s.start, win)}`}
          />
        )
      })}
      {stat && mark(stat.avg) && (
        <i
          className="bk-gantt-mark is-avg"
          style={{ left: pct(primarySpan!.start - win.origin + stat.avg, win.total) }}
          title={`Average of recent successful runs: ${formatDuration(stat.avg)}`}
        />
      )}
      {stat && mark(stat.p95) && (
        <i
          className="bk-gantt-mark is-p95"
          style={{ left: pct(primarySpan!.start - win.origin + stat.p95, win.total) }}
          title={`95th percentile of recent successful runs: ${formatDuration(stat.p95)}`}
        />
      )}
      {!primarySpan && <span className="bk-gantt-waiting">{primary ? statusMeta(primary.status).label : live ? 'Waiting' : 'Did not run'}</span>}
    </span>
  )
}
