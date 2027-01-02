import { Shuffle } from 'lucide-react'
import { outputSchemaForNode } from '../schema'
import { Section, type TypeFormProps } from '../forms/fields'
import { TransformRules } from '../forms/TransformRules'
import type { StepType } from './step'
import { rules } from './words'

function Transform({ ctx, nodes, edges }: TypeFormProps) {
  const input = edges.find((edge) => edge.to === ctx.node.id)
  const inputSchema = input ? outputSchemaForNode(input.from, nodes, edges) : undefined
  return (
    <Section title="Rules" description="Applied in order to every row.">
      <TransformRules ctx={ctx} inputSchema={inputSchema} />
    </Section>
  )
}

export const transform: StepType = {
  type: 'transform',
  label: 'Transform',
  glyph: Shuffle,
  description: 'Rename, filter, sort, aggregate and reshape rows',
  family: 'processing',
  input: true,
  output: true,
  maxInputs: 1,
  group: 'Processing',
  says: rules,
  Form: Transform,
}
