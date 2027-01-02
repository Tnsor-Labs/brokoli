import { useState } from 'react'
import { X } from 'lucide-react'
import type { LogEntry, Pipeline, Run } from '@brokoli/api'
import {
  Badge,
  Callout,
  EMPTY,
  IconButton,
  LoadError,
  LoadingLines,
  Select,
  StatusBadge,
  cx,
  formatDateTime,
  formatDuration,
  formatNumber,
  formatTime,
} from '@brokoli/ui'
import { RUN_ROW, attemptSpan, groupByAttempt, runElapsed, upstreamOf, type Row, type Window } from './fullTimeline'
import { isActive } from './model'
import { type Stat, stamp, offset, lastOf } from './timelineWords'
import { filterLines } from './logs'

export function Detail({
  selected,
  rows,
  run,
  pipeline,
  win,
  now,
  live,
  stat,
  statsState,
  logs,
  logsPending,
  logsError,
  onLogsRetry,
  onSelect,
  onClose,
}: {
  selected: string
  rows: Row[]
  run: Run
  pipeline?: Pipeline
  win: Window
  now: number
  live: boolean
  stat?: Stat
  statsState: 'pending' | 'error' | 'ok'
  logs?: LogEntry[]
  logsPending: boolean
  logsError: unknown
  onLogsRetry: () => unknown
  onSelect: (id: string) => void
  onClose: () => void
}) {
  const [level, setLevel] = useState('all')
  const isRun = selected === RUN_ROW
  const byId = new Map(rows.map((row) => [row.id, row]))
  const row = byId.get(selected)
  if (!isRun && !row) return null
  const primary = lastOf(row)
  const span = primary ? attemptSpan(primary, now) : null
  const own = (logs ?? []).filter((l) => (isRun ? !l.node_id : l.node_id === selected))
  const lines = filterLines(own, { level, search: '' })
  const groups = groupByAttempt(lines)
  const upstream = isRun
    ? []
    : upstreamOf(selected, pipeline?.edges).map((id) => {
        const up = byId.get(id)
        const last = lastOf(up)
        const s = last ? attemptSpan(last, now) : null
        return { id, name: up?.name ?? id, status: last?.status, end: s && !isActive(last?.status) ? s.end : null }
      })
  const lastEnd = Math.max(-Infinity, ...upstream.map((u) => u.end ?? -Infinity))
  const typical =
    statsState === 'pending'
      ? 'Loading'
      : statsState === 'error'
        ? 'Unavailable'
        : stat?.durations?.length
          ? `Average ${formatDuration(stat.avg)}, 95th percentile ${formatDuration(stat.p95)} over ${stat.durations.length} recent successful run${stat.durations.length === 1 ? '' : 's'}`
          : 'No recent successful runs to compare with'
  const status = isRun ? run.status : primary?.status
  const error = isRun ? run.error : primary?.error

  return (
    <aside className="bk-gantt-detail" aria-label={isRun ? 'Run details' : `Details of ${row!.name}`}>
      <header className="bk-gantt-detail-head">
        <div>
          <h2>{isRun ? 'Run' : row!.name}</h2>
          <p>
            {status ? <StatusBadge status={status} /> : <Badge tone="neutral">{live ? 'Waiting' : 'Did not run'}</Badge>}
            {!isRun && row!.type && <span className="bk-mono">{row!.type}</span>}
            {!isRun && row!.orphan && <span>Not in the current definition</span>}
          </p>
        </div>
        <IconButton size="sm" label="Close details" onClick={onClose}>
          <X size={15} aria-hidden="true" />
        </IconButton>
      </header>

      {isRun ? (
        <dl className="bk-gantt-facts">
          <dt>Started</dt>
          <dd>{formatDateTime(run.started_at)}</dd>
          <dt>Finished</dt>
          <dd>{live ? 'In progress' : formatDateTime(run.finished_at)}</dd>
          <dt>Duration</dt>
          <dd>{formatDuration(runElapsed(run, now))}</dd>
          <dt>Trigger</dt>
          <dd>{run.trigger || EMPTY}</dd>
          {run.trace_id && (
            <>
              <dt>Trace</dt>
              <dd className="bk-mono">{run.trace_id}</dd>
            </>
          )}
        </dl>
      ) : (
        <dl className="bk-gantt-facts">
          <dt>Duration</dt>
          <dd>{span ? formatDuration(span.duration) : EMPTY}</dd>
          <dt>Started</dt>
          <dd>{span ? `${formatTime(primary!.started_at)} (${offset(span.start, win)})` : EMPTY}</dd>
          <dt>Ended</dt>
          <dd>{span && !isActive(primary!.status) ? offset(span.end, win) : EMPTY}</dd>
          <dt>Queued for</dt>
          <dd>{typeof primary?.queue_ms === 'number' ? formatDuration(primary.queue_ms) : EMPTY}</dd>
          <dt>Rows</dt>
          <dd>{primary ? formatNumber(primary.row_count) : EMPTY}</dd>
          <dt>Throughput</dt>
          <dd>{typeof primary?.rows_per_sec === 'number' ? `${formatNumber(Math.round(primary.rows_per_sec), { compact: true })} rows/s` : EMPTY}</dd>
          <dt>Typical</dt>
          <dd>{typical}</dd>
          {primary?.trace_id && (
            <>
              <dt>Trace</dt>
              <dd className="bk-mono">{primary.trace_id}</dd>
            </>
          )}
        </dl>
      )}

      {error && (
        <Callout tone="danger" title={isRun ? 'Run error' : 'Node error'}>
          <pre className="bk-run-error">{error}</pre>
        </Callout>
      )}

      {!isRun && row!.attempts.length > 1 && (
        <section className="bk-gantt-section">
          <h3>Attempts</h3>
          <ol className="bk-gantt-list">
            {row!.attempts.map((a, i) => {
              const s = attemptSpan(a, now)
              return (
                <li key={a.id || i}>
                  <span className="bk-gantt-list-name">
                    <span>Attempt {(a.attempt ?? i) + 1}</span>
                    {a.error && <small>{a.error.split('\n')[0]}</small>}
                  </span>
                  <StatusBadge status={a.status} />
                  <span className="bk-mono">{s ? `${formatDuration(s.duration)} at ${offset(s.start, win)}` : EMPTY}</span>
                </li>
              )
            })}
          </ol>
        </section>
      )}

      {!isRun && (
        <section className="bk-gantt-section">
          <h3>Waited for</h3>
          {!pipeline ? (
            <p>Unknown without the pipeline definition.</p>
          ) : !upstream.length ? (
            <p>Nothing: this node has no upstream nodes.</p>
          ) : (
            <ul className="bk-gantt-list">
              {upstream.map((u) => (
                <li key={u.id}>
                  <button type="button" onClick={() => onSelect(u.id)} disabled={!byId.has(u.id)}>
                    <span className="bk-gantt-list-name">
                      <span>{u.name}</span>
                      {upstream.length > 1 && u.end !== null && u.end === lastEnd && <small className="bk-gantt-gate">Finished last</small>}
                    </span>
                    {u.status ? <StatusBadge status={u.status} /> : <span />}
                    <span className="bk-mono">{u.end !== null ? `ended ${offset(u.end, win)}` : 'did not finish'}</span>
                  </button>
                </li>
              ))}
            </ul>
          )}
        </section>
      )}

      <section className="bk-gantt-section">
        <div className="bk-gantt-logs-head">
          <h3>{isRun ? 'Run-level logs' : 'Logs'}</h3>
          <Select value={level} onChange={(e) => setLevel(e.target.value)} aria-label="Minimum level">
            <option value="all">All levels</option>
            <option value="info">Info and above</option>
            <option value="warning">Warnings and errors</option>
            <option value="error">Errors only</option>
          </Select>
        </div>
        {logsError ? (
          <LoadError what="The logs" error={logsError} onRetry={onLogsRetry} />
        ) : (
          <div className="bk-logs-body bk-gantt-logs" role="log">
            {logsPending ? (
              <LoadingLines label="Loading the logs" />
            ) : !lines.length ? (
              <div className="bk-logs-empty">
                {level !== 'all' ? 'No lines at this level.' : isRun ? 'No run-level log lines.' : live ? 'No log lines from this node yet.' : 'This node produced no logs.'}
              </div>
            ) : (
              groups.map((g) => (
                <div key={g.attempt ?? 'all'}>
                  {g.attempt !== null && <div className="bk-gantt-log-group">Attempt {g.attempt + 1}</div>}
                  {g.lines.map((l, i) => (
                    <div key={i} className={cx('bk-log-line', `is-${l.level === 'warn' ? 'warning' : l.level}`)}>
                      <time>{stamp(l.timestamp)}</time>
                      <span className="bk-log-level">{l.level}</span>
                      <span className="bk-log-msg">{l.message}</span>
                    </div>
                  ))}
                </div>
              ))
            )}
          </div>
        )}
      </section>
    </aside>
  )
}
