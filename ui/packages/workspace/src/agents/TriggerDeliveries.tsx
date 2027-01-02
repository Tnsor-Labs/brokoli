import { Fragment, useState } from 'react'
import { Link } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { RotateCw, Zap } from 'lucide-react'
import { triggersApi, type Agent, type AgentTrigger } from '@brokoli/api'
import { Badge, Drawer, EmptyState, IconButton, LoadError, LoadingTable, formatDateTime, formatRelative, useToast } from '@brokoli/ui'
import { canRedeliver, deliveryRun, deliveryStatus, isTestDelivery, lastOutcome } from './model'
import { usePipelineNames } from './triggers'

export function Deliveries({
  agent,
  trigger,
  onClose,
}: {
  agent: Agent
  trigger: AgentTrigger
  onClose: () => void
}) {
  const toast = useToast()
  const queryClient = useQueryClient()
  const key = ['agents', agent.id, 'triggers', trigger.id, 'deliveries']
  const deliveries = useQuery({
    queryKey: key,
    queryFn: () => triggersApi.deliveries(agent.id, trigger.id),
    refetchInterval: 5_000,
  })
  const { name: pipelineName } = usePipelineNames()
  const [open, setOpen] = useState<string | null>(null)

  const redeliver = async (id: string) => {
    try {
      await triggersApi.redeliver(agent.id, trigger.id, id)
      await queryClient.invalidateQueries({ queryKey: key })
      toast.success('Queued again', 'It is sent within a few seconds.')
    } catch (e) {
      toast.error('Not queued', e)
    }
  }
  const list = deliveries.data ?? []
  return (
    <Drawer
      title="Deliveries"
      description={`The newest 50 events this trigger sent to ${agent.name}, with every attempt.`}
      onClose={onClose}
      width={760}
    >
      {deliveries.isPending ? (
        <LoadingTable label="Loading deliveries" columns={[2, 1, 1]} />
      ) : deliveries.isError ? (
        <LoadError what="Deliveries" error={deliveries.error} onRetry={deliveries.refetch} />
      ) : !list.length ? (
        <EmptyState icon={<Zap size={20} aria-hidden="true" />} title="Nothing delivered yet">
          Events appear here as they happen. Send a test event to try the receiver now.
        </EmptyState>
      ) : (
        <table className="bk-table ag-log">
          <thead>
            <tr>
              <th scope="col">When</th>
              <th scope="col">Event</th>
              <th scope="col">About</th>
              <th scope="col">Status</th>
              <th scope="col">
                <span className="bk-sr-only">Actions</span>
              </th>
            </tr>
          </thead>
          <tbody>
            {list.map((d) => {
              const status = deliveryStatus(d, trigger.delivery)
              const run = deliveryRun(d)
              const outcome = lastOutcome(d)
              const expanded = open === d.id
              return (
                <Fragment key={d.id}>
                  <tr
                    className="is-clickable"
                    onClick={() => setOpen(expanded ? null : d.id)}
                    aria-expanded={expanded}
                  >
                    <td title={formatDateTime(d.created_at)}>{formatRelative(d.created_at)}</td>
                    <td>
                      <code>{d.event}</code>
                      {isTestDelivery(d) && (
                        <Badge tone="neutral" className="ag-test">
                          test
                        </Badge>
                      )}
                    </td>
                    <td>
                      {run ? (
                        <Link
                          to={`/pipelines/${encodeURIComponent(d.pipeline_id)}/runs?run=${encodeURIComponent(run)}`}
                          onClick={(e) => e.stopPropagation()}
                        >
                          {pipelineName(d.pipeline_id)}
                        </Link>
                      ) : d.pipeline_id ? (
                        pipelineName(d.pipeline_id)
                      ) : (
                        'A message to it'
                      )}
                    </td>
                    <td>
                      <Badge tone={status.tone}>{status.label}</Badge>
                      {outcome && <small className="ag-outcome">{outcome}</small>}
                    </td>
                    <td>
                      {canRedeliver(d, trigger.delivery) && (
                        <IconButton
                          size="sm"
                          label="Send it again"
                          onClick={(e) => {
                            e.stopPropagation()
                            void redeliver(d.id)
                          }}
                        >
                          <RotateCw size={14} aria-hidden="true" />
                        </IconButton>
                      )}
                    </td>
                  </tr>
                  {expanded && (
                    <tr className="ag-attempts">
                      <td colSpan={5}>
                        {d.attempts_log?.length ? (
                          <ol>
                            {d.attempts_log.map((a, i) => (
                              <li key={i}>
                                <span>{formatDateTime(a.at)}</span>
                                <span>
                                  {a.status_code ? `HTTP ${a.status_code}` : a.error || 'no answer'}
                                </span>
                                <span className="ws-muted">{a.duration_ms} ms</span>
                                {a.response && <code>{a.response}</code>}
                              </li>
                            ))}
                          </ol>
                        ) : (
                          <p className="ws-muted">
                            {trigger.delivery === 'feed'
                              ? 'A feed delivery is not sent; the agent reads it.'
                              : d.next_attempt_at
                                ? `Not tried yet; next attempt ${formatRelative(d.next_attempt_at)}.`
                                : 'No attempts recorded.'}
                          </p>
                        )}
                      </td>
                    </tr>
                  )}
                </Fragment>
              )
            })}
          </tbody>
        </table>
      )}
    </Drawer>
  )
}
