import { useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { Clock, ZoomIn, ZoomOut } from 'lucide-react'
import { observeApi, pipelineApi, runApi, shortId } from '@brokoli/api'
import {
  Badge,
  Button,
  Callout,
  Dot,
  EMPTY,
  EmptyState,
  IconButton,
  Page,
  PageHeader,
  Skeleton,
  StatusBadge,
  cx,
  errorMessage,
  formatDuration,
  formatNumber,
  statusMeta,
} from '@brokoli/ui'
import { keys, paths } from '../keys'
import { useNow, useRunActivity } from '../live'
import { RUN_ROW, attemptSpan, epoch, retryCount, rowsWritten, runElapsed, runWindow, ticks, timelineRows } from './fullTimeline'
import { isActive } from './model'
import { type Stat, pct, retries, lastOf } from './timelineWords'
import { Bars } from './TimelineBars'
import { Detail } from './TimelineDetail'
import './runs.css'
import './gantt.css'

const LABEL_W = 240

const MIN_ZOOM = 1

const MAX_ZOOM = 64

/*
 * Full execution timeline of one run: every node on a zoomable time axis,
 * every attempt drawn, recent typical durations marked, and a detail panel
 * with what the node waited for and its logs.
 *
 * Node names and edges come from the pipeline's current definition; core
 * has no route that returns the version a run used. Nodes the run executed
 * that the definition no longer has are still listed, by id.
 */
export function FullTimelinePage({ pipelineId, runId }: { pipelineId: string; runId: string }) {
  const queryClient = useQueryClient()
  const pipeline = useQuery({ queryKey: keys.pipeline(pipelineId), queryFn: () => pipelineApi.get(pipelineId) })
  const run = useQuery({ queryKey: keys.run(runId), queryFn: () => runApi.get(runId) })
  const logs = useQuery({ queryKey: keys.runLogs(runId), queryFn: () => runApi.logs(runId) })
  // Optional: typical durations from recent successful runs. A failure only hides the markers.
  const stats = useQuery({ queryKey: keys.nodeStats(pipelineId), queryFn: () => observeApi.nodeStats(pipelineId, 10), staleTime: 60_000 })
  const live = isActive(run.data?.status)
  const now = useNow(live ? 1000 : 60_000)

  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: keys.run(runId), exact: true })
    void queryClient.invalidateQueries({ queryKey: keys.runLogs(runId) })
  }
  useRunActivity(refresh, live)
  // One last reload when the run finishes: the final durations and log lines arrive with it.
  const wasLive = useRef(live)
  useEffect(() => {
    if (wasLive.current && !live) void queryClient.invalidateQueries({ queryKey: keys.runLogs(runId) })
    wasLive.current = live
  }, [live, queryClient, runId])

  const r = run.data
  const p = pipeline.data
  const rows = useMemo(() => timelineRows(p?.nodes ?? [], r?.node_runs), [p?.nodes, r?.node_runs])
  const win = r ? runWindow(r, now) : null
  const hasChart = Boolean(win)
  const [selected, setSelected] = useState<string | null>(null)

  // Zoom: the track is `zoom` times the visible width; the scroll position is kept anchored under the pointer.
  const [zoom, setZoom] = useState(1)
  const scroller = useRef<HTMLDivElement>(null)
  const [viewport, setViewport] = useState(0)
  const trackPx = Math.max(200, (viewport - LABEL_W) * zoom)
  const anchor = useRef<{ fraction: number; px: number } | null>(null)

  useLayoutEffect(() => {
    const el = scroller.current
    if (!el) return
    const observer = new ResizeObserver(() => setViewport(el.clientWidth))
    observer.observe(el)
    setViewport(el.clientWidth)
    return () => observer.disconnect()
  }, [hasChart])

  useLayoutEffect(() => {
    const el = scroller.current
    const a = anchor.current
    if (!el || !a) return
    el.scrollLeft = a.fraction * trackPx - a.px
    anchor.current = null
  }, [trackPx])

  const applyZoom = (next: number, pointerPx?: number) => {
    const el = scroller.current
    if (!el) return
    const clamped = Math.min(MAX_ZOOM, Math.max(MIN_ZOOM, next))
    const px = pointerPx ?? (el.clientWidth - LABEL_W) / 2
    anchor.current = { fraction: (el.scrollLeft + px) / trackPx, px }
    setZoom(clamped)
  }
  const zoomTo = useRef(applyZoom)
  zoomTo.current = applyZoom
  const zoomNow = useRef(zoom)
  zoomNow.current = zoom

  // Ctrl or Cmd with the wheel (and trackpad pinch) zooms. React's wheel listener is passive, so this one is native.
  useEffect(() => {
    const el = scroller.current
    if (!el) return
    const onWheel = (e: WheelEvent) => {
      if (!e.ctrlKey && !e.metaKey) return
      e.preventDefault()
      const px = e.clientX - el.getBoundingClientRect().left - LABEL_W
      if (px < 0) return
      const delta = Math.max(-50, Math.min(50, e.deltaY))
      zoomTo.current(zoomNow.current * Math.exp(-delta * 0.005), px)
    }
    el.addEventListener('wheel', onWheel, { passive: false })
    return () => el.removeEventListener('wheel', onWheel)
  }, [hasChart])

  const fit = () => {
    anchor.current = null
    setZoom(1)
    if (scroller.current) scroller.current.scrollLeft = 0
  }

  const rowRefs = useRef(new Map<string, HTMLButtonElement>())
  const order = [RUN_ROW, ...rows.map((row) => row.id)]
  const onKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return
    e.preventDefault()
    const i = selected ? order.indexOf(selected) : -1
    const next = order[Math.min(order.length - 1, Math.max(0, i + (e.key === 'ArrowDown' ? 1 : -1)))]
    setSelected(next)
    rowRefs.current.get(next)?.focus()
  }
  const setRef = (id: string) => (el: HTMLButtonElement | null) => {
    if (el) rowRefs.current.set(id, el)
    else rowRefs.current.delete(id)
  }

  const crumbs = (
    <nav className="bk-crumbs" aria-label="Breadcrumb">
      <Link to={paths.list}>Pipelines</Link>
      <span aria-hidden="true">/</span>
      <Link to={paths.runs(pipelineId, runId)}>{p?.name ?? 'Runs'}</Link>
      <span aria-hidden="true">/</span>
      <span aria-current="page">Timeline of run {shortId(runId)}</span>
    </nav>
  )

  if (run.isError)
    return (
      <Page wide>
        {crumbs}
        <Callout
          tone="danger"
          title="This run could not be loaded"
          action={
            <Link className="bk-button bk-button-secondary bk-button-sm" to={paths.runs(pipelineId)}>
              Back to runs
            </Link>
          }
        >
          {errorMessage(run.error)}
        </Callout>
      </Page>
    )

  const elapsed = r ? runElapsed(r, now) : null
  const started = rows.filter((row) => row.firstStart !== null).length
  const written = rowsWritten(rows)
  const orphans = rows.filter((row) => row.orphan).length
  const statFor = (id: string): Stat | undefined => stats.data?.nodes?.[id]
  const showMarks = Boolean(stats.data?.nodes && Object.keys(stats.data.nodes).length)
  const axis = win ? ticks(win.total, trackPx) : null
  const gridStyle = { '--label-w': `${LABEL_W}px`, '--track-w': `${trackPx}px`, width: LABEL_W + trackPx } as CSSProperties

  return (
    <Page wide className="bk-gantt-page">
      {crumbs}
      <PageHeader
        title={p?.name ?? (pipeline.isError ? 'Run timeline' : <Skeleton width={260} height={32} />)}
        description={`Run ${shortId(runId)}: when each node ran, how long it took, what it waited for, and its logs.`}
        meta={
          r && (
            <>
              <StatusBadge status={r.status} />
              {r.trigger && <Badge tone="neutral">{r.trigger}</Badge>}
              {r.pipeline_version !== undefined && r.pipeline_version > 0 && <Badge tone="neutral">Version {r.pipeline_version}</Badge>}
            </>
          )
        }
        actions={
          <Link className="bk-button bk-button-secondary bk-button-md" to={paths.runs(pipelineId, runId)}>
            Back to the run
          </Link>
        }
      />

      {r && (
        <dl className="bk-gantt-metrics">
          <div>
            <dt>Duration</dt>
            <dd>{formatDuration(elapsed)}</dd>
          </div>
          <div>
            <dt>Nodes run</dt>
            <dd>
              {started} of {rows.length}
            </dd>
          </div>
          <div>
            <dt>Retries</dt>
            <dd>{retryCount(rows)}</dd>
          </div>
          <div title="Rows reported by the sink nodes that ran. Adding up every node would count each row once per node it passed through.">
            <dt>Rows written</dt>
            <dd>{written === null ? EMPTY : formatNumber(written, { compact: true })}</dd>
          </div>
          {r.trace_id && (
            <div>
              <dt>Trace</dt>
              <dd className="bk-mono" title={r.trace_id}>
                {r.trace_id.slice(0, 16)}
              </dd>
            </div>
          )}
        </dl>
      )}

      {(pipeline.isError || orphans > 0) && (
        <div className="bk-gantt-notes">
          {pipeline.isError && (
            <Callout tone="warning" title="The pipeline definition could not be loaded">
              {errorMessage(pipeline.error)} Nodes are listed by id, and what each node waited for is unknown.
            </Callout>
          )}
          {orphans > 0 && (
            <Callout tone="info">
              {orphans === 1 ? 'One node' : `${orphans} nodes`} this run executed {orphans === 1 ? 'is' : 'are'} no longer in the pipeline, so{' '}
              {orphans === 1 ? 'it is' : 'they are'} listed by id. Names and dependencies shown are those of the current definition.
            </Callout>
          )}
        </div>
      )}

      {run.isPending ? (
        <div className="bk-gantt-chart" aria-busy="true">
          <div className="bk-gantt-notes" style={{ padding: 18 }}>
            {Array.from({ length: 6 }, (_, i) => (
              <Skeleton key={i} height={24} />
            ))}
          </div>
        </div>
      ) : !win || !r ? (
        <EmptyState icon={<Clock size={20} aria-hidden="true" />} title={live ? 'No node has started yet' : 'This run has no timing data'}>
          {live ? 'Bars appear here as nodes start.' : 'No node recorded a start time, so there is nothing to place on a timeline.'}
        </EmptyState>
      ) : (
        <>
          <div className="bk-gantt-toolbar">
            <div className="bk-gantt-legend" aria-label="Legend">
              {(['success', 'running', 'failed', 'pending', 'cancelled'] as const).map((s) => (
                <span key={s}>
                  <Dot tone={statusMeta(s).tone} /> {statusMeta(s).label}
                </span>
              ))}
              <span>
                <Dot tone="neutral" /> Earlier attempt (faded)
              </span>
              {showMarks && (
                <>
                  <span>
                    <i className="bk-gantt-mark is-avg" aria-hidden="true" /> Average
                  </span>
                  <span>
                    <i className="bk-gantt-mark is-p95" aria-hidden="true" /> 95th percentile
                  </span>
                </>
              )}
            </div>
            <div className="bk-gantt-zoom">
              <span className="bk-gantt-hint">Ctrl or Cmd and scroll to zoom</span>
              <IconButton size="sm" label="Zoom out" onClick={() => applyZoom(zoom / 2)} disabled={zoom <= MIN_ZOOM}>
                <ZoomOut size={15} aria-hidden="true" />
              </IconButton>
              <output aria-label="Zoom level">{zoom < 10 ? zoom.toFixed(1).replace(/\.0$/, '') : Math.round(zoom)}x</output>
              <IconButton size="sm" label="Zoom in" onClick={() => applyZoom(zoom * 2)} disabled={zoom >= MAX_ZOOM}>
                <ZoomIn size={15} aria-hidden="true" />
              </IconButton>
              <Button size="sm" variant="ghost" onClick={fit} disabled={zoom === 1}>
                Fit
              </Button>
            </div>
          </div>

          <div className={cx('bk-gantt-body', selected && 'has-detail')}>
            <div className="bk-gantt-chart">
              <div ref={scroller} className="bk-gantt-scroll" onKeyDown={onKeyDown}>
                <div className="bk-gantt-inner" style={gridStyle}>
                  <div className="bk-gantt-axis" aria-hidden="true">
                    <span>Time from start</span>
                    <span className="bk-gantt-ticks">
                      {axis!.offsets.map((t) => (
                        <span key={t} style={{ left: pct(t, win.total) }}>
                          {t === 0 ? '0' : formatDuration(t)}
                        </span>
                      ))}
                    </span>
                  </div>
                  <div className="bk-gantt-gridlines" aria-hidden="true">
                    {axis!.offsets.slice(1).map((t) => (
                      <i key={t} style={{ left: pct(t, win.total) }} />
                    ))}
                  </div>

                  <button
                    ref={setRef(RUN_ROW)}
                    type="button"
                    className={cx('bk-gantt-row', 'is-run', selected === RUN_ROW && 'is-selected')}
                    aria-pressed={selected === RUN_ROW}
                    onClick={() => setSelected(selected === RUN_ROW ? null : RUN_ROW)}
                  >
                    <span className="bk-gantt-label">
                      <span className="bk-gantt-name">
                        <strong>Run</strong>
                        <small>Totals and run-level logs</small>
                      </span>
                      <span className="bk-gantt-dur">{formatDuration(elapsed)}</span>
                    </span>
                    <span className="bk-gantt-track">
                      <i
                        className={cx('bk-gantt-bar', 'is-run', `bk-tone-${statusMeta(r.status).tone}`, live && 'is-live')}
                        style={{ left: pct((epoch(r.started_at) ?? win.origin) - win.origin, win.total), width: pct(elapsed ?? 0, win.total) }}
                      />
                    </span>
                  </button>

                  {rows.map((row) => {
                    const primary = lastOf(row)
                    const s = primary ? attemptSpan(primary, now) : null
                    const n = row.attempts.length - 1
                    return (
                      <button
                        key={row.id}
                        ref={setRef(row.id)}
                        type="button"
                        className={cx('bk-gantt-row', selected === row.id && 'is-selected', primary?.status === 'failed' && 'is-failed')}
                        aria-pressed={selected === row.id}
                        onClick={() => setSelected(selected === row.id ? null : row.id)}
                      >
                        <span className="bk-gantt-label">
                          <span className="bk-gantt-name">
                            <strong title={row.name}>{row.name}</strong>
                            {row.orphan && <small>Not in the current definition</small>}
                          </span>
                          {n > 0 && <em className="bk-gantt-retry">{retries(n)}</em>}
                          <span className="bk-gantt-dur">{s ? formatDuration(s.duration) : ''}</span>
                        </span>
                        <Bars row={row} win={win} now={now} live={live} stat={statFor(row.id)} />
                      </button>
                    )
                  })}
                </div>
              </div>
            </div>

            {selected && (
              <Detail
                key={selected}
                selected={selected}
                rows={rows}
                run={r}
                pipeline={p}
                win={win}
                now={now}
                live={live}
                stat={statFor(selected)}
                statsState={stats.isPending ? 'pending' : stats.isError ? 'error' : 'ok'}
                logs={logs.data}
                logsPending={logs.isPending}
                logsError={logs.error}
                onLogsRetry={logs.refetch}
                onSelect={(id) => {
                  setSelected(id)
                  rowRefs.current.get(id)?.scrollIntoView({ block: 'nearest' })
                }}
                onClose={() => setSelected(null)}
              />
            )}
          </div>
        </>
      )}
    </Page>
  )
}
