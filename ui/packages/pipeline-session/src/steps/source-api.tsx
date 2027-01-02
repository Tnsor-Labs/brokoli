import { Globe } from 'lucide-react'
import { ConnectionField, DatasetSchemaField, LegacyKeyNotice, MapField, Section, SelectField, TextField, str, type TypeFormProps } from '../forms/fields'
import { HTTP_TYPES } from './http'
import type { StepType } from './step'
import { address, dots, trimmed } from './words'

function SourceApi({ ctx }: TypeFormProps) {
  const method = str(ctx.get('method')) || 'GET'
  const response = str(ctx.get('response')) || 'dataset'
  const legacy = str(ctx.get('response_path'))
  return (
    <>
      <Section title="Request">
        <ConnectionField
          ctx={ctx}
          types={HTTP_TYPES}
          noneLabel="No connection (full URL below)"
          hint="A connection supplies the base URL, headers and credentials."
        />
        <TextField
          ctx={ctx}
          name="url"
          label="URL"
          mono
          required
          templatable
          placeholder={ctx.get('conn_id') ? '/v1/orders' : 'https://api.example.com/v1/orders'}
          hint={
            ctx.get('conn_id')
              ? "A path starting with / is appended to the connection's base URL."
              : undefined
          }
        />
        <SelectField
          ctx={ctx}
          name="method"
          label="Method"
          options={['GET', 'POST', 'PUT', 'PATCH', 'DELETE']}
          defaultLabel="GET"
        />
        {['POST', 'PUT', 'PATCH'].includes(method) && (
          <TextField
            ctx={ctx}
            name="body"
            label="Request body"
            multiline
            mono
            rows={5}
            templatable
            placeholder='{"since": "${interval.start}"}'
            hint="Sent as written. Set a Content-Type header if the API needs one."
          />
        )}
        <MapField ctx={ctx} name="params" label="Query parameters" addLabel="Add a parameter" />
        <MapField
          ctx={ctx}
          name="headers"
          label="Headers"
          addLabel="Add a header"
          keyPlaceholder="Header-Name"
        />
      </Section>
      {response === 'dataset' && (
        <Section title="Dataset schema">
          <DatasetSchemaField ctx={ctx} />
        </Section>
      )}
      <Section title="Response">
        <SelectField
          ctx={ctx}
          name="response"
          label="Treat the response as"
          defaultLabel="a dataset of records"
          options={[
            { value: 'dataset', label: 'A dataset of records' },
            { value: 'scalar', label: 'A single value' },
            { value: 'artifact', label: 'A file artifact' },
          ]}
        />
        {response === 'dataset' && (
          <TextField
            ctx={ctx}
            name="records"
            label="Records path"
            mono
            placeholder="data.items"
            hint="Dot path to the array of records. Leave empty when the body is the array."
          />
        )}
        {response === 'scalar' && (
          <TextField ctx={ctx} name="value_path" label="Value path" mono placeholder="meta.total" />
        )}
        <LegacyKeyNotice
          ctx={ctx}
          name="response_path"
          fix={{
            label: 'Move it to Records path',
            patch: { records: legacy, response_path: undefined },
          }}
        >
          The engine reads the record location from "Records path". The old setting "{legacy}" is
          ignored.
        </LegacyKeyNotice>
      </Section>
    </>
  )
}

export const sourceApi: StepType = {
  type: 'source_api',
  label: 'API Source',
  glyph: Globe,
  description: 'Fetch records from an HTTP API',
  family: 'source',
  input: false,
  output: true,
  maxInputs: 0,
  group: 'Sources',
  says: (c) => dots(trimmed(c.method).replace(/^get$/i, ''), address(c.url) || trimmed(c.conn_id)),
  Form: SourceApi,
}
