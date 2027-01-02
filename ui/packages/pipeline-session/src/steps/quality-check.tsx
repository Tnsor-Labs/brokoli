import { ShieldCheck } from 'lucide-react'
import { outputSchemaForNode } from '../schema'
import { Section, SelectField, type TypeFormProps } from '../forms/fields'
import { QualityRules } from '../forms/QualityRules'
import type { StepType } from './step'
import { checks } from './words'

function QualityCheck({ ctx, nodes, edges }: TypeFormProps) {
  const input = edges.find((edge) => edge.to === ctx.node.id)
  const inputSchema = input ? outputSchemaForNode(input.from, nodes, edges) : undefined
  return (
    <Section title="Checks">
      <SelectField
        ctx={ctx}
        name="on_failure"
        label="Default when a check fails"
        defaultLabel="warn and continue"
        options={[
          { value: 'block', label: 'Block the run' },
          { value: 'warn', label: 'Warn and continue' },
        ]}
      />
      <QualityRules ctx={ctx} schema={inputSchema} />
    </Section>
  )
}

export const qualityCheck: StepType = {
  type: 'quality_check',
  label: 'Quality Check',
  glyph: ShieldCheck,
  description: 'Assert rules about the data, then block or warn',
  family: 'processing',
  input: true,
  output: true,
  maxInputs: 1,
  group: 'Processing',
  says: checks,
  Form: QualityCheck,
}
