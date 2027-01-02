import { useState, type FormEvent } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { triggersApi, type Agent, type AgentTrigger, type TriggerEventType } from '@brokoli/api'
import { Button, Callout, Checkbox, Field, Input, Modal, SegmentedControl, Select, errorMessage, useToast } from '@brokoli/ui'
import { COOLDOWNS, cooldownLabel, triggerProblem } from './model'
import { triggersKey, usePipelineNames } from './triggers'

export function TriggerForm({
  agent,
  existing,
  types,
  onClose,
  onSecret,
}: {
  agent: Agent
  existing?: AgentTrigger
  types: TriggerEventType[]
  onClose: () => void
  onSecret: (secret: string) => void
}) {
  const queryClient = useQueryClient()
  const toast = useToast()
  const { pipelines } = usePipelineNames()
  const [delivery, setDelivery] = useState<'webhook' | 'feed'>(existing?.delivery ?? 'webhook')
  const [url, setUrl] = useState(existing?.url ?? '')
  const [events, setEvents] = useState<string[]>(existing?.events ?? ['run.failed'])
  const [pipeline, setPipeline] = useState(existing?.pipeline_id ?? '')
  const [cooldown, setCooldown] = useState(existing?.cooldown_seconds ?? 1800)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const problem = triggerProblem({ delivery, url, events })
  const cooldowns = COOLDOWNS.includes(cooldown)
    ? COOLDOWNS
    : [...COOLDOWNS, cooldown].sort((a, b) => a - b)

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    if (problem || busy) return
    setBusy(true)
    setError('')
    const body = {
      events,
      pipeline_id: pipeline,
      cooldown_seconds: cooldown,
      ...(delivery === 'webhook' ? { url: url.trim() } : {}),
    }
    try {
      if (existing) {
        await triggersApi.update(agent.id, existing.id, body)
        toast.success('Trigger saved')
      } else {
        const res = await triggersApi.create(agent.id, { ...body, delivery })
        if (res.secret) onSecret(res.secret)
        toast.success(
          'Trigger made',
          delivery === 'feed' ? `${agent.name} reads its events from its feed.` : undefined,
        )
      }
      await queryClient.invalidateQueries({ queryKey: triggersKey(agent.id) })
      onClose()
    } catch (err) {
      setError(errorMessage(err))
      setBusy(false)
    }
  }
  const toggle = (name: string, on: boolean) =>
    setEvents((cur) => (on ? [...cur, name] : cur.filter((e) => e !== name)))

  return (
    <Modal
      title={existing ? 'Edit trigger' : 'New trigger'}
      description={`When one of these events happens, ${agent.name} is told, and starts from there with its own token.`}
      onClose={onClose}
      dismissible={!busy}
      size="lg"
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button
            variant="primary"
            type="submit"
            form="ag-trigger-form"
            loading={busy}
            disabled={Boolean(problem)}
          >
            {existing ? 'Save trigger' : 'Make trigger'}
          </Button>
        </>
      }
    >
      <form id="ag-trigger-form" className="ws-form" onSubmit={submit} noValidate>
        <Field
          label="How the agent hears about it"
          hint={
            existing
              ? 'This cannot change; make a new trigger instead.'
              : delivery === 'webhook'
                ? 'Each event is posted, signed, to a URL the agent listens on.'
                : 'For an agent with no URL: it reads its events with its own token (the next_events MCP tool).'
          }
        >
          <SegmentedControl
            label="How the agent hears about it"
            value={delivery}
            onChange={(v) => !existing && setDelivery(v)}
            options={[
              { value: 'webhook', label: 'Webhook' },
              { value: 'feed', label: 'Feed' },
            ]}
          />
        </Field>
        {delivery === 'webhook' && (
          <Field label="URL" required>
            <Input
              autoFocus={!existing}
              value={url}
              inputMode="url"
              placeholder="https://agents.example.com/brokoli"
              onChange={(e) => setUrl(e.target.value)}
            />
          </Field>
        )}
        <fieldset className="ag-fieldset">
          <legend>Events</legend>
          {types.map((t) => (
            <Checkbox
              key={t.name}
              label={<code>{t.name}</code>}
              description={t.description}
              checked={events.includes(t.name)}
              onChange={(e) => toggle(t.name, e.target.checked)}
            />
          ))}
        </fieldset>
        <div className="ws-row-2 ag-row-2">
          <Field label="Pipelines" hint="Only pipelines the agent may see are ever delivered.">
            <Select value={pipeline} onChange={(e) => setPipeline(e.target.value)}>
              <option value="">Every pipeline in this workspace</option>
              {pipelines.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name}
                </option>
              ))}
            </Select>
          </Field>
          <Field
            label="Cooldown"
            hint="After telling the agent, wait this long before telling it the same about the same pipeline."
          >
            <Select value={String(cooldown)} onChange={(e) => setCooldown(Number(e.target.value))}>
              {cooldowns.map((s) => (
                <option key={s} value={s}>
                  {cooldownLabel(s)}
                </option>
              ))}
            </Select>
          </Field>
        </div>
        {(error || (problem && events.length === 0)) && (
          <Callout tone="danger" title={existing ? 'Not saved' : 'Not made'}>
            {error || problem}
          </Callout>
        )}
      </form>
    </Modal>
  )
}
