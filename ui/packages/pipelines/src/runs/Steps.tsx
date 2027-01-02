import { useMemo } from 'react'
import { Link } from 'react-router-dom'
import { Maximize2 } from 'lucide-react'
import type { Pipeline, Run } from '@brokoli/api'
import { PipelineGraph } from '@brokoli/pipeline-session'
import { SegmentedControl, formatDuration, formatNumber } from '@brokoli/ui'
import { paths } from '../keys'
import { Timeline } from './Timeline'
import { isActive, nodeStatuses, primaryAttempts, waitLabel } from './model'

export type Shape = 'timeline' | 'graph'

/** The steps of a run, in time or as the pipeline draws them. Choosing one fills the panel beside it. */
export function Steps({
  pipeline,
  run,
  now,
  shape,
  onShape,
  selected,
  onSelect,
}: {
  pipeline: Pipeline
  run: Run
  now: number
  shape: Shape
  onShape: (shape: Shape) => void
  selected: string | null
  onSelect: (id: string | null) => void
}) {
  const nodeNames = Object.fromEntries(pipeline.nodes.map((n) => [n.id, n.name || n.id]))
  const statuses = useMemo(() => nodeStatuses(run), [run])
  const lines = useMemo(
    () =>
      Object.fromEntries(
        [...primaryAttempts(run.node_runs).values()]
          .filter((nr) => !isActive(nr.status))
          .map((nr) => [nr.node_id, [nr.row_count ? `${formatNumber(nr.row_count)} rows` : '', formatDuration(nr.duration_ms)].filter(Boolean).join(', ')]),
      ),
    [run],
  )
  const choose = (id: string) => onSelect(id === selected ? null : id)
  return (
    <section className="rn-steps" aria-label="Steps">
      <header className="rn-bar">
        <SegmentedControl
          label="Show the steps as"
          size="sm"
          value={shape}
          onChange={onShape}
          options={[
            { value: 'timeline', label: 'Timeline' },
            { value: 'graph', label: 'Graph' },
          ]}
        />
        <Link className="bk-icon-button bk-icon-button-sm" to={paths.timeline(pipeline.id, run.id)} title="Open the timeline on a page of its own" aria-label="Open the timeline on a page of its own">
          <Maximize2 size={14} aria-hidden="true" />
        </Link>
      </header>
      {run.status === 'waiting' && !!run.waits?.length && (
        <ul className="bk-run-waits" aria-label="What this run waits for">
          {run.waits.map((w) => (
            <li key={w.node_id}>
              <strong>{w.node_id ? (nodeNames[w.node_id] ?? w.node_id) : 'This run'}</strong> {waitLabel(w)}
              {w.run_id && (
                <>
                  {' '}
                  <Link to={paths.runs(pipeline.id, w.run_id)}>Open the run before it</Link>
                </>
              )}
            </li>
          ))}
        </ul>
      )}
      {shape === 'graph' ? (
        <div className="rn-graph">
          <PipelineGraph nodes={pipeline.nodes} edges={pipeline.edges} statuses={statuses} lines={lines} selected={selected} onSelect={choose} />
        </div>
      ) : (
        <Timeline run={run} nodes={pipeline.nodes} now={now} selected={selected} onSelect={choose} />
      )}
    </section>
  )
}
