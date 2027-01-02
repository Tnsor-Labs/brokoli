import { Database } from 'lucide-react'
import { DatasetSchemaField, ScriptField, Section, type TypeFormProps } from '../forms/fields'
import { DatabaseTarget } from './database'
import type { StepType } from './step'
import { dots, query, trimmed } from './words'

function SourceDb({ ctx }: TypeFormProps) {
  return (
    <Section title="Query">
      <DatabaseTarget ctx={ctx} />
      <ScriptField ctx={ctx} name="query" label="SQL query" language="sql" required />
      <DatasetSchemaField ctx={ctx} />
    </Section>
  )
}

export const sourceDb: StepType = {
  type: 'source_db',
  label: 'Database Source',
  glyph: Database,
  description: 'Run a SQL query against a database',
  family: 'source',
  input: false,
  output: true,
  maxInputs: 0,
  group: 'Sources',
  says: (c) => dots(query(c.query), trimmed(c.conn_id)),
  Form: SourceDb,
}
