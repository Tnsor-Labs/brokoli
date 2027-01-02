import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { runApi, type PhysicalInstance, type Run, type RunEvent } from '@brokoli/api'
import { LoadError, StatusBadge, cx, formatDateTime, formatDuration, formatNumber } from '@brokoli/ui'
import { keys } from '../keys'
import { chronicleDetail, chronicleLabel } from './model'

/** The name of a part of a step that ran in many. A step that ran whole carries its own name there. */
const part = (i: PhysicalInstance) => (i.instance_key === i.logical_node_id ? '' : i.instance_key)

/** What happened to a run or a step, in order: each try, each copy of a step that ran many times, each event. */
export function History({ run, events, step, nodeNames }: { run: Run; events: RunEvent[]; step: string | null; nodeNames: Record<string, string> }) {
  const instances = useQuery({ queryKey: keys.runInstances(run.id), queryFn: () => runApi.instances(run.id) })
  const [open, setOpen] = useState<string | null>(null)
  const tries = instances.data?.filter((i) => !step || i.logical_node_id === step) ?? []
  // One try of each step says no more than the timeline does.
  const many = tries.some((i) => i.attempt > 0 || part(i))
  const shown = events.filter((e) => e.event_type !== 'attempt.query')
  return (
    <div className="rn-history">
      {instances.isError && <LoadError what="The tries of each step" error={instances.error} onRetry={instances.refetch} />}
      {many && (
        <div className="bk-data-table">
          <table>
            <thead>
              <tr>
                {!step && <th>Step</th>}
                <th>Part</th>
                <th>Status</th>
                <th className="is-num">Try</th>
                <th className="is-num">Rows</th>
                <th className="is-num">Took</th>
              </tr>
            </thead>
            <tbody>
              {tries.map((i) => (
                <tr key={`${i.logical_node_id}-${i.instance_key}-${i.attempt}`}>
                  {!step && <td>{nodeNames[i.logical_node_id] ?? i.logical_node_id}</td>}
                  <td>{part(i) || 'all of it'}</td>
                  <td>
                    <StatusBadge status={i.status} />
                  </td>
                  <td className="is-num">{i.attempt + 1}</td>
                  <td className="is-num">{formatNumber(i.row_count)}</td>
                  <td className="is-num">{formatDuration(i.duration_ms)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {shown.length === 0 ? (
        <p className="bk-muted">{step ? 'Nothing happened to this step in this run.' : 'Nothing is recorded for this run.'}</p>
      ) : (
        <ol className="bk-events">
          {shown.map((e) => {
            const key = `${e.id}-${e.created_at}`
            const facts = Object.entries(e.payload ?? {})
            return (
              <li key={key} className={cx(e.event_type.endsWith('failed') && 'is-failed', open === key && 'is-open')}>
                <button type="button" onClick={() => setOpen(open === key ? null : key)} aria-expanded={open === key} disabled={!facts.length}>
                  <i aria-hidden="true" />
                  <span className="bk-event-main">
                    <strong>{chronicleLabel(e.event_type)}</strong>
                    <span>{chronicleDetail(e)}</span>
                  </span>
                  <span className="bk-event-side">
                    {!step && <span>{e.node_id ? (nodeNames[e.node_id] ?? e.node_id) : 'Run'}</span>}
                    <time>{formatDateTime(e.created_at)}</time>
                  </span>
                </button>
                {open === key && (
                  <dl className="rn-event-facts">
                    {facts.map(([k, v]) => (
                      <div key={k}>
                        <dt>{k.replaceAll('_', ' ')}</dt>
                        <dd>{typeof v === 'object' ? JSON.stringify(v) : String(v)}</dd>
                      </div>
                    ))}
                  </dl>
                )}
              </li>
            )
          })}
        </ol>
      )}
    </div>
  )
}
