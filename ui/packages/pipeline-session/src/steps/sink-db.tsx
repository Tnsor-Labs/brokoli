import { DatabaseBackup } from 'lucide-react'
import { outputSchemaForNode } from '../schema'
import { CheckField, ListField, Section, SelectField, TextField, str, type TypeFormProps } from '../forms/fields'
import { WRITE_DB_TYPES, WRITE_MODES, DatabaseTarget } from './database'
import type { StepType } from './step'
import { dots, trimmed } from './words'

function SinkDb({ ctx, nodes, edges }: TypeFormProps) {
  const fromSqlGenerate = edges.some(
    (e) => e.to === ctx.node.id && nodes.find((n) => n.id === e.from)?.type === 'sql_generate',
  )
  const input = edges.find((edge) => edge.to === ctx.node.id)
  const inputSchema = input ? outputSchemaForNode(input.from, nodes, edges) : undefined
  const mode = str(ctx.get('mode')) || 'append'
  return (
    <>
      <Section title="Destination">
        <DatabaseTarget ctx={ctx} types={WRITE_DB_TYPES} />
        <TextField
          ctx={ctx}
          name="table"
          label="Table"
          mono
          required={!fromSqlGenerate}
          templatable
          placeholder="analytics.orders"
          hint={
            fromSqlGenerate
              ? 'Optional: the upstream SQL Generate node supplies the statements.'
              : 'schema.table is allowed.'
          }
        />
      </Section>
      <Section title="Write behaviour">
        <SelectField
          ctx={ctx}
          name="mode"
          label="Mode"
          options={WRITE_MODES}
          defaultLabel="append rows"
        />
        {mode === 'upsert' && (
          <ListField
            ctx={ctx}
            name="key_columns"
            label="Key columns"
            required
            placeholder="id"
            schema={inputSchema}
            hint="Rows with the same key are updated instead of inserted. ClickHouse does not support upsert."
          />
        )}
        {mode === 'overwrite' && (
          <CheckField
            ctx={ctx}
            name="truncate"
            label="Use TRUNCATE"
            description="Faster than DELETE on large tables."
          />
        )}
        <CheckField ctx={ctx} name="create_table" label="Create the table if it does not exist" />
        <TextField
          ctx={ctx}
          name="table_engine"
          label="Table engine (ClickHouse)"
          mono
          placeholder="MergeTree ORDER BY id"
        />
      </Section>
    </>
  )
}

export const sinkDb: StepType = {
  type: 'sink_db',
  label: 'Database Sink',
  glyph: DatabaseBackup,
  description: 'Write rows into a database table',
  family: 'output',
  input: true,
  output: false,
  maxInputs: 1,
  group: 'Outputs',
  says: (c) => dots(trimmed(c.table), trimmed(c.mode).replace(/^append$/, ''), trimmed(c.conn_id)),
  Form: SinkDb,
}
