import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Ban, RotateCcw, StepForward } from 'lucide-react'
import { ApiError, runApi, shortId, type Pipeline, type Run } from '@brokoli/api'
import { Badge, Button, Callout, LoadError, Skeleton, StatusBadge, cx } from '@brokoli/ui'
import { keys } from '../keys'
import { RunFacts } from './RunFacts'
import { RunFailure } from './RunFailure'
import { StepPanel } from './StepPanel'
import { Steps, type Shape } from './Steps'
import { Waiting } from './Waiting'
import type { View } from './address'
import { failedStep, isActive } from './model'
import { useRunActions } from './useRunActions'

/*
 * One run: its facts, its steps, and beside them everything about the step that is chosen. A run
 * that failed opens on the step that broke it, so the reason and its log are the first thing to see.
 */
export function RunDetail({
  pipeline,
  runId,
  now,
  usual,
  before,
  step,
  view,
  onStep,
  onView,
  onSelectRun,
}: {
  pipeline: Pipeline
  runId: string
  now: number
  usual: number | null
  before: Run | undefined
  /** Undefined when nobody chose one yet. */
  step: string | null | undefined
  view: View
  onStep: (step: string | null) => void
  onView: (view: View) => void
  onSelectRun: (id: string) => void
}) {
  const [shape, setShape] = useState<Shape>('timeline')
  const run = useQuery({ queryKey: keys.run(runId), queryFn: () => runApi.get(runId) })
  const actions = useRunActions({ pipeline, run: run.data, onSelectRun })

  if (run.isPending) return <RunLoading />
  if (run.isError)
    return run.error instanceof ApiError && run.error.status === 404 ? (
      <Callout tone="warning" title="This run is no longer there">
        Runs are deleted after the time that the server keeps them.
      </Callout>
    ) : (
      <LoadError what="The run" error={run.error} onRetry={run.refetch} />
    )

  const r = run.data
  const broke = failedStep(r)?.node_id ?? null
  const chosen = step === undefined ? broke : step
  return (
    <section className="rn-run" aria-label={`Run ${shortId(r.id)}`}>
      <header className="rn-head">
        <StatusBadge status={r.status} />
        <h2>
          Run <span className="bk-mono">{shortId(r.id)}</span>
        </h2>
        {r.cancel_requested && isActive(r.status) && <Badge tone="warning">Cancelling</Badge>}
        <RunFacts run={r} now={now} usual={usual} onSelectRun={onSelectRun} />
        <div className="rn-actions">
          {actions.can.cancel && (
            <Button size="sm" variant="danger" icon={<Ban size={14} aria-hidden="true" />} onClick={actions.cancel} disabled={r.cancel_requested}>
              Cancel run
            </Button>
          )}
          {actions.can.resume && (
            <Button size="sm" icon={<StepForward size={14} aria-hidden="true" />} onClick={actions.resume} loading={actions.busy === 'resume'} title="A new run that uses again what succeeded in this one">
              Resume
            </Button>
          )}
          {actions.can.again && (
            <Button size="sm" icon={<RotateCcw size={14} aria-hidden="true" />} onClick={actions.again} loading={actions.busy === 'again'}>
              Run again
            </Button>
          )}
        </div>
      </header>
      <RunFailure key={r.id} run={r} nodeNames={Object.fromEntries(pipeline.nodes.map((n) => [n.id, n.name || n.id]))} />
      <div className={cx('rn-work', shape === 'graph' && 'is-graph')}>
        <Steps pipeline={pipeline} run={r} now={now} shape={shape} onShape={setShape} selected={chosen} onSelect={onStep} />
        <StepPanel
          pipeline={pipeline}
          run={r}
          before={before}
          step={chosen}
          view={view}
          now={now}
          onView={onView}
          onWhole={() => onStep(null)}
          onRunFrom={chosen && actions.can.from(chosen) ? () => actions.from(chosen) : undefined}
        />
      </div>
      {actions.dialog}
    </section>
  )
}

/** The same places as a run, so the page does not jump when it comes. */
export function RunLoading() {
  return (
    <section className="rn-run" aria-busy="true" aria-label="Loading the run">
      <header className="rn-head">
        <Skeleton width={84} height={24} />
        <Skeleton width={130} height={22} />
        <Skeleton width={340} height={16} />
      </header>
      <div className="rn-work">
        <div className="rn-steps">
          <Waiting rows={5} label="Loading the steps" />
        </div>
        <div className="rn-panel">
          <Waiting rows={9} label="Loading the log" />
        </div>
      </div>
    </section>
  )
}
