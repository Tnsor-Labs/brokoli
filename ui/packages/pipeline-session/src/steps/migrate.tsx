import { ArrowRightLeft } from 'lucide-react'
import { CheckField, ConnectionField, ListField, NumberField, ScriptField, Section, SelectField, TextField, str, type TypeFormProps } from '../forms/fields'
import { DB_TYPES, WRITE_DB_TYPES, DIALECTS, WRITE_MODES } from './database'
import type { StepType } from './step'
import { dots, query, trimmed } from './words'

function Migrate({ ctx }: TypeFormProps) {
  const mode = str(ctx.get('mode')) || 'append'
  return (
    <>
      <Section title="Source">
        <ConnectionField
          ctx={ctx}
          idKey="source_conn_id"
          uriKey="source_uri"
          types={DB_TYPES}
          label="Source connection"
          noneLabel="Enter a source URI instead"
        />
        {!ctx.get('source_conn_id') && (
          <TextField ctx={ctx} name="source_uri" label="Source URI" mono required />
        )}
        <ScriptField ctx={ctx} name="source_query" label="Source query" language="sql" required />
      </Section>
      <Section title="Destination">
        <ConnectionField
          ctx={ctx}
          idKey="dest_conn_id"
          uriKey="dest_uri"
          types={WRITE_DB_TYPES}
          label="Destination connection"
          noneLabel="Enter a destination URI instead"
        />
        {!ctx.get('dest_conn_id') && (
          <TextField ctx={ctx} name="dest_uri" label="Destination URI" mono required />
        )}
        <TextField
          ctx={ctx}
          name="dest_table"
          label="Destination table"
          mono
          required
          templatable
        />
        <SelectField
          ctx={ctx}
          name="dialect"
          label="Dialect"
          options={DIALECTS}
          defaultLabel="inferred from the destination"
        />
        <SelectField
          ctx={ctx}
          name="mode"
          label="Mode"
          options={WRITE_MODES}
          defaultLabel="append rows"
        />
        {mode === 'upsert' && (
          <ListField ctx={ctx} name="key_columns" label="Key columns" required />
        )}
        <NumberField
          ctx={ctx}
          name="chunk_size"
          label="Rows per chunk"
          defaultValue={5000}
          min={1}
        />
        <CheckField ctx={ctx} name="create_table" label="Create the table if it does not exist" />
      </Section>
    </>
  )
}

export const migrate: StepType = {
  type: 'migrate',
  label: 'DB Migration',
  glyph: ArrowRightLeft,
  description: 'Copy a table from one database to another',
  family: 'migration',
  input: false,
  output: false,
  maxInputs: 0,
  group: 'Migration',
  says: (c) => dots(query(c.source_query), trimmed(c.dest_table)),
  Form: Migrate,
}
