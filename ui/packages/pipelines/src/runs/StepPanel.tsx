import { useMemo, type ReactNode } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { PencilLine, StepForward, X } from 'lucide-react'
import { runApi, type Pipeline, type Run } from '@brokoli/api'
import { Button, EmptyState, IconButton, LoadError, StatusBadge, Tabs, formatDuration, formatNumber } from '@brokoli/ui'
import { keys, paths } from '../keys'
import { History } from './History'
import { LogView } from './LogView'
import { NodeData } from './NodeData'
import { Provenance } from './Provenance'
import { Queries } from './Queries'
import { Waiting } from './Waiting'
import type { View } from './address'
import { primaryAttempts, runDuration } from './model'

/*
 * All there is to know about one step of a run, or about the whole run when no step is chosen.
 * Every view follows that choice: the log is the step's log, the queries are the step's queries.
 */
export function StepPanel({
  pipeline,
  run,
  before,
  step,
  view,
  now,
  onView,
  onWhole,
  onRunFrom,
}: {
  pipeline: Pipeline
  run: Run
  /** The last run before this one that succeeded, to compare with. */
  before: Run | undefined
  step: string | null
  view: View
  now: number
  onView: (view: View) => void
  onWhole: () => void
  onRunFrom?: () => void
}) {
  const events = useQuery({ queryKey: keys.runEvents(run.id), queryFn: () => runApi.events(run.id) })
  const nodeNames = useMemo(() => Object.fromEntries(pipeline.nodes.map((n) => [n.id, n.name || n.id])), [pipeline.nodes])
  const attempts = useMemo(() => primaryAttempts(run.node_runs), [run.node_runs])
  const ofStep = events.data?.filter((e) => !step || e.node_id === step)
  const queries = ofStep?.filter((e) => e.event_type === 'attempt.query').length
  const attempt = step ? attempts.get(step) : undefined
  // Data is always of one step. With none chosen it is what the run ended with.
  const made = attempt ?? [...attempts.values()].filter((nr) => nr.row_count > 0).at(-1)

  const withEvents = (what: string, show: (events: NonNullable<typeof ofStep>) => ReactNode) =>
    events.isPending ? <Waiting label={`Loading ${what.toLowerCase()}`} /> : events.isError ? <LoadError what={what} error={events.error} onRetry={events.refetch} /> : show(ofStep!)

  return (
    <section className="rn-panel" aria-label={step ? `Step ${nodeNames[step] ?? step}` : 'The whole run'}>
      <header className="rn-bar">
        <h3>{step ? (nodeNames[step] ?? step) : 'The whole run'}</h3>
        {step && (attempt ? <StatusBadge status={attempt.status} /> : <span className="bk-muted">Did not run</span>)}
        <span className="rn-panel-size">
          {attempt ? [attempt.row_count ? `${formatNumber(attempt.row_count)} rows` : '', formatDuration(attempt.duration_ms)].filter(Boolean).join(', ') : step ? '' : formatDuration(runDuration(run, now))}
        </span>
        {step && pipeline.nodes.some((n) => n.id === step) && (
          <Link className="bk-button bk-button-ghost bk-button-sm" to={paths.editor(pipeline.id, step)}>
            <PencilLine size={14} aria-hidden="true" /> Edit step
          </Link>
        )}
        {onRunFrom && (
          <Button size="sm" variant="ghost" icon={<StepForward size={14} aria-hidden="true" />} onClick={onRunFrom}>
            Run from here
          </Button>
        )}
        {step && (
          <IconButton size="sm" label="Back to the whole run" onClick={onWhole}>
            <X size={15} aria-hidden="true" />
          </IconButton>
        )}
      </header>
      <Tabs
        label="What to see"
        value={view}
        onChange={onView}
        items={[
          { id: 'logs', label: 'Logs' },
          { id: 'data', label: 'Data' },
          { id: 'queries', label: 'Queries', count: queries || undefined },
          { id: 'provenance', label: 'Provenance' },
          { id: 'history', label: 'History' },
        ]}
      />
      <div className={`rn-view is-${view}`}>
        {view === 'logs' && <LogView run={run} step={step} nodeNames={nodeNames} onWhole={onWhole} />}
        {view === 'data' &&
          (made ? (
            <NodeData
              key={made.node_id}
              runId={run.id}
              node={made}
              name={nodeNames[made.node_id] ?? made.node_id}
              from={pipeline.edges.filter((e) => e.to === made.node_id && attempts.has(e.from)).map((e) => ({ id: e.from, name: nodeNames[e.from] ?? e.from }))}
            />
          ) : (
            <EmptyState title={step ? 'This step made no data' : 'No data yet'}>A sample of what a step made is here once it has finished.</EmptyState>
          ))}
        {view === 'queries' && withEvents('Queries', (list) => <Queries events={list} nodeNames={nodeNames} />)}
        {view === 'provenance' && <Provenance run={run} before={before} step={step} nodeNames={nodeNames} nodes={pipeline.nodes} changedSince={Date.parse(pipeline.updated_at ?? '') > Date.parse(run.started_at ?? '')} />}
        {view === 'history' && withEvents('The history', (list) => <History run={run} events={list} step={step} nodeNames={nodeNames} />)}
      </div>
    </section>
  )
}
