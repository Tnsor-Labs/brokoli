import { Combine } from 'lucide-react'
import { Section, str, type TypeFormProps } from '../forms/fields'
import type { StepType } from './step'

function Union({ ctx }: TypeFormProps) {
  return (
    <Section title="Union">
      <p className="ps-form-note">
        Concatenates every connected input into one dataset. Connect at least two inputs, or one
        from a fan-out node.
      </p>
      {str(ctx.get('mode')) && str(ctx.get('mode')) !== 'union' && (
        <p className="ps-form-warning">Unsupported mode "{str(ctx.get('mode'))}".</p>
      )}
    </Section>
  )
}

// Authored through the SDKs: it is shown and edited, and not offered for adding.
export const union: StepType = {
  type: 'union',
  label: 'Union',
  glyph: Combine,
  description: 'Concatenate several inputs into one dataset',
  family: 'processing',
  input: true,
  output: true,
  maxInputs: -1,
  Form: Union,
}
