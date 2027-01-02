import { FileCode2 } from 'lucide-react'
import { CheckField, NumberField, Section, SelectField, TextField, type TypeFormProps } from '../forms/fields'
import { DIALECTS } from './database'
import type { StepType } from './step'
import { dots, trimmed } from './words'

function SqlGenerate({ ctx }: TypeFormProps) {
  return (
    <Section
      title="SQL output"
      description="Produces one row with a sql_output column; connect it to a File Output (SQL) or a Database Sink."
    >
      <TextField ctx={ctx} name="table" label="Table name" mono required />
      <SelectField
        ctx={ctx}
        name="dialect"
        label="Dialect"
        options={DIALECTS}
        defaultLabel="Generic SQL"
      />
      <NumberField ctx={ctx} name="batch_size" label="Rows per INSERT" defaultValue={100} min={1} />
      <CheckField ctx={ctx} name="create_table" label="Include CREATE TABLE IF NOT EXISTS" />
    </Section>
  )
}

export const sqlGenerate: StepType = {
  type: 'sql_generate',
  label: 'SQL Generate',
  glyph: FileCode2,
  description: 'Turn rows into INSERT statements',
  family: 'processing',
  input: true,
  output: true,
  maxInputs: 1,
  group: 'Processing',
  says: (c) => dots(trimmed(c.table), trimmed(c.dialect)),
  Form: SqlGenerate,
}
