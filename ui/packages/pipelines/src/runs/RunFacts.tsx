import type { ReactNode } from 'react'
import { shortId, type Run } from '@brokoli/api'
import { formatDateTime, formatDuration, formatRelative } from '@brokoli/ui'
import { RunAgents } from './RunAgents'
import { isActive, runDuration, triggeredByLabel } from './model'

function Fact({ name, children }: { name: string; children: ReactNode }) {
  return (
    <div>
      <dt>{name}</dt>
      <dd>{children}</dd>
    </div>
  )
}

/** When, how long, by whom and with what: the facts of a run in one line. */
export function RunFacts({ run, now, usual, onSelectRun }: { run: Run; now: number; usual: number | null; onSelectRun: (id: string) => void }) {
  const by = triggeredByLabel(run.triggered_by) ?? (run.trigger === 'manual' ? 'a person' : run.trigger)
  const params = Object.entries(run.params ?? {})
  return (
    <dl className="rn-facts">
      <Fact name="Started">
        <time dateTime={run.started_at ?? undefined} title={formatDateTime(run.started_at)}>
          {run.started_at ? formatRelative(run.started_at, now) : 'Not yet'}
        </time>
      </Fact>
      <Fact name={isActive(run.status) ? 'Running for' : 'Took'}>
        {formatDuration(runDuration(run, now))}
        {usual !== null && <small>usually {formatDuration(usual)}</small>}
      </Fact>
      {by && <Fact name="Started by">{by}</Fact>}
      {run.pipeline_version ? <Fact name="Pipeline">version {run.pipeline_version}</Fact> : null}
      {run.data_interval_start && (
        <Fact name="Data of">
          {formatDateTime(run.data_interval_start)} to {formatDateTime(run.data_interval_end)}
        </Fact>
      )}
      {run.resumed_from_run_id && (
        <Fact name="Resumed from">
          <button type="button" className="bk-link" onClick={() => onSelectRun(run.resumed_from_run_id!)}>
            run {shortId(run.resumed_from_run_id)}
          </button>
        </Fact>
      )}
      {params.length > 0 && (
        <Fact name="Parameters">
          {params.map(([k, v]) => (
            <code key={k}>
              {k}={v}
            </code>
          ))}
        </Fact>
      )}
      <RunAgents runId={run.id} pipelineId={run.pipeline_id} finishedAt={run.finished_at} />
    </dl>
  )
}
