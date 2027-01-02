import { Send } from 'lucide-react'
import { ConnectionField, MapField, NumberField, Section, SelectField, TextField, type TypeFormProps } from '../forms/fields'
import { HTTP_TYPES } from './http'
import type { StepType } from './step'
import { address, dots, trimmed } from './words'

function SinkApi({ ctx }: TypeFormProps) {
  return (
    <Section
      title="Request"
      description="Rows are sent as JSON arrays, one request per batch. Any HTTP status of 400 or above fails the node."
    >
      <ConnectionField ctx={ctx} types={HTTP_TYPES} noneLabel="No connection (full URL below)" />
      <TextField
        ctx={ctx}
        name="url"
        label="URL"
        mono
        required
        templatable
        placeholder="https://api.example.com/ingest"
      />
      <SelectField
        ctx={ctx}
        name="method"
        label="Method"
        options={['POST', 'PUT', 'PATCH']}
        defaultLabel="POST"
      />
      <NumberField
        ctx={ctx}
        name="batch_size"
        label="Rows per request"
        defaultValue={100}
        min={1}
      />
      <MapField
        ctx={ctx}
        name="headers"
        label="Headers"
        addLabel="Add a header"
        keyPlaceholder="Header-Name"
        hint="Content-Type: application/json is always sent."
      />
    </Section>
  )
}

export const sinkApi: StepType = {
  type: 'sink_api',
  label: 'API Sink',
  glyph: Send,
  description: 'Send rows to an HTTP endpoint in batches',
  family: 'output',
  input: true,
  output: false,
  maxInputs: 1,
  group: 'Outputs',
  says: (c) => dots(trimmed(c.method), address(c.url) || trimmed(c.conn_id)),
  Form: SinkApi,
}
