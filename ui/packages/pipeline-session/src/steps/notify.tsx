import { Bell } from 'lucide-react'
import { Section, SelectField, TextField, str, type TypeFormProps } from '../forms/fields'
import type { StepType } from './step'
import { address, dots, trimmed } from './words'

function Notify({ ctx }: TypeFormProps) {
  const slack = str(ctx.get('notify_type')) === 'slack'
  return (
    <Section title="Notification">
      <SelectField
        ctx={ctx}
        name="notify_type"
        label="Send via"
        defaultLabel="webhook"
        options={[
          { value: 'webhook', label: 'Webhook' },
          { value: 'slack', label: 'Slack' },
        ]}
      />
      <TextField
        ctx={ctx}
        name="webhook_url"
        label={slack ? 'Slack webhook URL' : 'Webhook URL'}
        mono
        required
      />
      {slack && (
        <TextField ctx={ctx} name="channel" label="Channel" mono placeholder="#data-alerts" />
      )}
      <TextField
        ctx={ctx}
        name="message"
        label="Message"
        multiline
        rows={3}
        placeholder="Pipeline {{pipeline}} completed"
        hint="{{pipeline}}, {{run_id}} and {{rows}} are filled in."
      />
    </Section>
  )
}

export const notify: StepType = {
  type: 'notify',
  label: 'Notify',
  glyph: Bell,
  description: 'Post a message to Slack or a webhook',
  family: 'integration',
  input: true,
  output: false,
  maxInputs: 1,
  group: 'Extensions',
  says: (c) =>
    trimmed(c.webhook_url)
      ? dots(trimmed(c.notify_type) === 'slack' ? 'Slack' : 'Webhook', address(c.webhook_url, true))
      : '',
  Form: Notify,
}
