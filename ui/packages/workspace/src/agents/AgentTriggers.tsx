import { useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Plus, Zap } from 'lucide-react'
import { triggersApi, type Agent, type AgentTrigger } from '@brokoli/api'
import { Button, Callout, ConfirmDialog, EmptyState, LoadError, LoadingLines, Menu, Switch, useToast } from '@brokoli/ui'
import { cooldownLabel, deliveryTarget } from './model'
import { triggersKey, usePipelineNames, SecretOnce } from './triggers'
import { TriggerForm } from './TriggerForm'
import { Deliveries } from './TriggerDeliveries'
import '../workspace.css'
import './agents.css'

/**
 * An agent's triggers (ADR-047): which run events it is told about, where
 * they go, and every delivery. Exported for a distribution's own agent
 * page as well as the one here.
 */
export function AgentTriggers({ agent }: { agent: Agent }) {
  const queryClient = useQueryClient()
  const toast = useToast()
  const key = triggersKey(agent.id)
  const triggers = useQuery({ queryKey: key, queryFn: () => triggersApi.list(agent.id) })
  const types = useQuery({
    queryKey: ['agents', 'trigger-events'],
    queryFn: triggersApi.eventTypes,
    staleTime: 300_000,
  })
  const { name: pipelineName } = usePipelineNames()
  const [editing, setEditing] = useState<AgentTrigger | 'new' | null>(null)
  const [logFor, setLogFor] = useState<AgentTrigger | null>(null)
  const [removing, setRemoving] = useState<AgentTrigger | null>(null)
  const [rotating, setRotating] = useState<AgentTrigger | null>(null)
  const [secret, setSecret] = useState<string | null>(null)

  const refresh = () => queryClient.invalidateQueries({ queryKey: key })
  const setEnabled = async (t: AgentTrigger, enabled: boolean) => {
    try {
      await triggersApi.update(agent.id, t.id, { enabled })
      await refresh()
    } catch (e) {
      toast.error(enabled ? 'Not enabled' : 'Not disabled', e)
    }
  }
  const sendTest = async (t: AgentTrigger) => {
    try {
      const res = await triggersApi.test(agent.id, t.id)
      toast.success(
        'Test event queued',
        `About ${pipelineName(res.pipeline_id)}. It carries "test": true.`,
      )
    } catch (e) {
      toast.error('No test event sent', e)
    }
  }

  if (types.data === null)
    return (
      <Callout tone="info" title="Triggers are not available here">
        This server does not deliver run events to agents.
      </Callout>
    )
  const list = triggers.data ?? []
  return (
    <section className="ag-section" aria-labelledby="ag-triggers">
      <div className="ag-section-head">
        <div>
          <h2 id="ag-triggers">Triggers</h2>
          <p className="ws-muted">
            Tell {agent.name} when runs fail, are blocked or recover, so it starts work on its own.
          </p>
        </div>
        {!agent.disabled && (
          <Button
            variant="secondary"
            icon={<Plus size={15} aria-hidden="true" />}
            onClick={() => setEditing('new')}
          >
            New trigger
          </Button>
        )}
      </div>
      {secret && <SecretOnce secret={secret} onDismiss={() => setSecret(null)} />}
      {triggers.isPending ? (
        <LoadingLines label="Loading triggers" rows={3} />
      ) : triggers.isError ? (
        <LoadError what="Triggers" error={triggers.error} onRetry={triggers.refetch} />
      ) : !list.length ? (
        <div className="ws-empty">
          <EmptyState icon={<Zap size={20} aria-hidden="true" />} title="No triggers yet">
            Without one, {agent.name} only works when someone asks it to. A trigger posts each
            failed run to the agent's URL, or keeps it in a feed the agent reads.
          </EmptyState>
        </div>
      ) : (
        <div className="bk-table-wrap">
          <table className="bk-table ag-table">
            <thead>
              <tr>
                <th scope="col">Events</th>
                <th scope="col">Pipelines</th>
                <th scope="col">Delivered to</th>
                <th scope="col">Cooldown</th>
                <th scope="col">On</th>
                <th scope="col">
                  <span className="bk-sr-only">Actions</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {list.map((t) => (
                <tr key={t.id} className={t.enabled ? undefined : 'is-disabled'}>
                  <td>
                    <div className="ag-events">
                      {t.events.map((e) => (
                        <code key={e}>{e}</code>
                      ))}
                    </div>
                  </td>
                  <td>{t.pipeline_id ? pipelineName(t.pipeline_id) : 'Every pipeline'}</td>
                  <td>
                    <span
                      className={t.delivery === 'feed' ? undefined : 'ag-url'}
                      title={t.url || undefined}
                    >
                      {deliveryTarget(t)}
                    </span>
                  </td>
                  <td>{cooldownLabel(t.cooldown_seconds)}</td>
                  <td>
                    <Switch
                      checked={t.enabled}
                      label={t.enabled ? 'Disable this trigger' : 'Enable this trigger'}
                      disabled={agent.disabled}
                      onChange={(next) => void setEnabled(t, next)}
                    />
                  </td>
                  <td>
                    <div className="ws-actions">
                      <Button size="sm" variant="ghost" onClick={() => setLogFor(t)}>
                        Deliveries
                      </Button>
                      <Menu
                        label={`Actions for this trigger`}
                        align="end"
                        items={[
                          {
                            id: 'edit',
                            label: 'Edit',
                            onSelect: () => setEditing(t),
                            disabled: agent.disabled,
                          },
                          {
                            id: 'test',
                            label: 'Send a test event',
                            onSelect: () => void sendTest(t),
                            disabled: !t.enabled,
                          },
                          ...(t.delivery === 'webhook'
                            ? [
                                {
                                  id: 'rotate',
                                  label: 'New signing secret',
                                  onSelect: () => setRotating(t),
                                },
                              ]
                            : []),
                          'separator' as const,
                          {
                            id: 'remove',
                            label: 'Remove',
                            tone: 'danger' as const,
                            onSelect: () => setRemoving(t),
                          },
                        ]}
                      />
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {editing && (
        <TriggerForm
          agent={agent}
          existing={editing === 'new' ? undefined : editing}
          types={types.data ?? []}
          onClose={() => setEditing(null)}
          onSecret={setSecret}
        />
      )}
      {logFor && <Deliveries agent={agent} trigger={logFor} onClose={() => setLogFor(null)} />}
      {removing && (
        <ConfirmDialog
          title="Remove this trigger?"
          tone="danger"
          confirmLabel="Remove trigger"
          onCancel={() => setRemoving(null)}
          onConfirm={async () => {
            try {
              await triggersApi.remove(agent.id, removing.id)
              await refresh()
              toast.success('Trigger removed')
            } catch (e) {
              toast.error('Not removed', e)
            }
            setRemoving(null)
          }}
        >
          {agent.name} is no longer told about these events. Deliveries still waiting are not sent.
        </ConfirmDialog>
      )}
      {rotating && (
        <ConfirmDialog
          title="Make a new signing secret?"
          confirmLabel="Make a new secret"
          onCancel={() => setRotating(null)}
          onConfirm={async () => {
            try {
              const res = await triggersApi.rotateSecret(agent.id, rotating.id)
              setSecret(res.secret)
              await refresh()
            } catch (e) {
              toast.error('No new secret', e)
            }
            setRotating(null)
          }}
        >
          For 24 hours deliveries are signed with the new secret and the old one, so you have a day
          to give the receiver the new one.
        </ConfirmDialog>
      )}
    </section>
  )
}
