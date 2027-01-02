import { useMemo, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Ban, ExternalLink, X } from 'lucide-react'
import { Link } from 'react-router-dom'
import { pipelineApi, runApi, shortId, type Pipeline } from '@brokoli/api'
import type { EditorRuns } from '@brokoli/pipeline-session'
import { Button, EmptyState, IconButton, LoadError, SegmentedControl, StatusBadge, formatDuration, formatRelative } from '@brokoli/ui'
import { keys, paths } from '../keys'
import { useNow, useRunActivity } from '../live'
import { LogView } from './LogView'
import { NodeData, Sample } from './NodeData'
import { Waiting } from './Waiting'
import { failedStep, isActive, nodeStatuses, primaryAttempts, runDuration, splitError, stepLines } from './model'
import { useRunActions } from './useRunActions'
import './runs.css'

const namesOf = (pipeline: Pipeline) => Object.fromEntries(pipeline.nodes.map((n) => [n.id, n.name || n.id]))

const useRunQuery = (runId: string | null) => useQuery({ queryKey: keys.run(runId ?? ''), queryFn: () => runApi.get(runId!), enabled: Boolean(runId) })

/** The run that was asked for, or else the last one that has ended. */
function useRunOrLast(pipelineId: string, runId: string | null) {
  const last = useQuery({
    queryKey: keys.lastRun(pipelineId),
    queryFn: async () => (await pipelineApi.runsPage(pipelineId, undefined, 10)).items?.find((r) => !isActive(r.status))?.id ?? null,
    enabled: !runId,
  })
  const run = useRunQuery(runId ?? last.data ?? null)
  const first = runId || last.data ? run : last
  return { run: run.data, pending: first.isPending, error: first.error, retry: first.refetch }
}

/** How a run goes, under the canvas of the editor, with the log of the run or of the chosen step. */
const Panel: EditorRuns['Panel'] = ({ pipeline, runId, step, onStep, onClose }) => {
  const run = useRunQuery(runId)
  const r = run.data
  const active = isActive(r?.status)
  const now = useNow(active ? 1000 : 30_000)
  const nodeNames = useMemo(() => namesOf(pipeline), [pipeline])
  const actions = useRunActions({ pipeline, run: r, onSelectRun: () => {} })
  const broke = r && failedStep(r)
  const error = r?.status === 'cancelled' ? undefined : (broke?.error ?? r?.error)
  return (
    <section className="rn-in-editor" aria-label={`Run ${shortId(runId)}`}>
      <header>
        {r && <StatusBadge status={r.status} />}
        <h3>
          Run <span className="bk-mono">{shortId(runId)}</span>
        </h3>
        {r && <span className="bk-muted">{active ? formatDuration(runDuration(r, now)) : `${formatRelative(r.started_at, now)}, took ${formatDuration(runDuration(r, now))}`}</span>}
        {error ? (
          <p role="alert">
            {broke ? (
              <button type="button" className="bk-link" onClick={() => onStep(broke.node_id)}>
                {nodeNames[broke.node_id] ?? broke.node_id}
              </button>
            ) : (
              'The run'
            )}{' '}
            failed: {splitError(error).says}
          </p>
        ) : (
          <p className="bk-muted">{step ? `Log of ${nodeNames[step] ?? step}` : 'Log of the whole run. Choose a step to see only its own.'}</p>
        )}
        {actions.can.cancel && (
          <Button size="sm" variant="ghost" icon={<Ban size={14} aria-hidden="true" />} onClick={actions.cancel} disabled={r?.cancel_requested}>
            Cancel run
          </Button>
        )}
        <Link className="bk-button bk-button-ghost bk-button-sm" to={paths.runs(pipeline.id, runId)}>
          <ExternalLink size={14} aria-hidden="true" /> Open run
        </Link>
        <IconButton size="sm" label="Close the run" onClick={onClose}>
          <X size={15} aria-hidden="true" />
        </IconButton>
      </header>
      {run.isError ? (
        <LoadError what="The run" error={run.error} onRetry={run.refetch} />
      ) : r ? (
        <LogView run={r} step={step} nodeNames={nodeNames} onWhole={() => onStep(null)} />
      ) : (
        <Waiting rows={5} label="Loading the run" />
      )}
      {actions.dialog}
    </section>
  )
}

/** The rows that a step read or made, in the editor's panel of that step. */
const StepData: EditorRuns['StepData'] = ({ pipeline, runId, step, side }) => {
  const { run, pending, error, retry } = useRunOrLast(pipeline.id, runId)
  const now = useNow()
  const names = namesOf(pipeline)
  const [from, setFrom] = useState<string>()
  if (error) return <LoadError what="The data" error={error} onRetry={retry} />
  if (pending) return <Waiting rows={8} label="Loading the data" />
  const attempts = primaryAttempts(run?.node_runs)
  const before = pipeline.edges.filter((e) => e.to === step && attempts.has(e.from)).map((e) => e.from)
  const source = from && before.includes(from) ? from : before[0]
  const attempt = attempts.get(side === 'input' ? source : step)
  if (!run || !attempt || isActive(attempt.status))
    return (
      <EmptyState title={run && isActive(run.status) ? 'Not there yet' : 'No data yet'}>
        {run && isActive(run.status)
          ? 'It is here once the step has finished.'
          : side === 'input'
            ? 'After a run, the rows that this step reads are here.'
            : 'After a run, the rows that this step makes are here.'}
      </EmptyState>
    )
  return (
    <div className="rn-node-data">
      <p className="bk-muted">
        From{' '}
        <Link className="bk-link" to={paths.runs(pipeline.id, run.id)}>
          run {shortId(run.id)}
        </Link>
        , {formatRelative(run.started_at, now)}.
      </p>
      {side === 'output' ? (
        <NodeData runId={run.id} node={attempt} name={names[step] ?? step} />
      ) : (
        <>
          {before.length > 1 && (
            <SegmentedControl label="Read from" size="sm" value={source} onChange={setFrom} options={[...new Set(before)].map((id) => ({ value: id, label: names[id] ?? id }))} />
          )}
          <Sample key={source} runId={run.id} nodeId={source} name={names[source] ?? source} rowCount={attempt.row_count} />
        </>
      )}
    </div>
  )
}

/** Runs in the editor: see EditorRuns. */
export const editorRuns: EditorRuns = {
  useRun(pipelineId, runId) {
    const queryClient = useQueryClient()
    const run = useRunQuery(runId).data
    useRunActivity(() => {
      void queryClient.invalidateQueries({ queryKey: keys.lastRun(pipelineId) })
      if (!runId) return
      void queryClient.invalidateQueries({ queryKey: keys.run(runId), exact: true })
    })
    return useMemo(() => (run ? { statuses: nodeStatuses(run), lines: stepLines(run) } : null), [run])
  },
  Panel,
  StepData,
}
