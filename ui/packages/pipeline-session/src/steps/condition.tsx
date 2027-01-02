import { Split } from 'lucide-react'
import { Field, Input } from '@brokoli/ui'
import { isConditionSupported } from '../expression'
import { Section, str, type TypeFormProps } from '../forms/fields'
import type { StepType } from './step'
import { line } from './words'

const CONDITION_EXAMPLES = [
  'row_count > 0',
  'column_exists("email")',
  'null_pct("email") < 5',
  'max("amount") <= 10000',
  'always_true',
]

function Condition({ ctx }: TypeFormProps) {
  const expr = str(ctx.get('expression'))
  const supported = !expr || isConditionSupported(expr)
  return (
    <Section
      title="Condition"
      description="Connections leaving this node are marked true or false. Downstream nodes on the branch that does not match are skipped."
    >
      <Field
        label="Expression"
        error={
          supported
            ? undefined
            : 'Not in the supported grammar. Under IR 2.1 the server rejects it; under IR 2.0 it silently evaluates to false.'
        }
        hint={
          !expr
            ? 'Empty passes everything through as true.'
            : supported
              ? 'Supported expression.'
              : undefined
        }
      >
        <Input
          mono
          value={expr}
          placeholder="row_count > 0"
          onChange={(e) =>
            ctx.set({ expression: e.target.value }, `field:${ctx.node.id}:expression`)
          }
        />
      </Field>
      <div className="ps-examples">
        {CONDITION_EXAMPLES.map((ex) => (
          <button
            key={ex}
            type="button"
            onClick={() => ctx.set({ expression: ex })}
            disabled={ctx.readonly}
          >
            {ex}
          </button>
        ))}
      </div>
    </Section>
  )
}

export const condition: StepType = {
  type: 'condition',
  label: 'If / Else',
  glyph: Split,
  description: 'Continue or skip downstream nodes based on the data',
  family: 'control',
  input: true,
  output: true,
  maxInputs: 1,
  group: 'Flow control',
  says: (c) => line(c.expression),
  Form: Condition,
}
