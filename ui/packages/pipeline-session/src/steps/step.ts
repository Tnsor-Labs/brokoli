import type { ComponentType } from 'react'
import type { LucideIcon } from 'lucide-react'
import type { TypeFormProps } from '../forms/fields'

export type Family = 'source' | 'processing' | 'output' | 'integration' | 'migration' | 'control'

/** The groups of the library, in the order it shows them. */
export const PALETTE_GROUPS = [
  'Sources',
  'Processing',
  'Outputs',
  'Extensions',
  'Migration',
  'Flow control',
] as const
export type PaletteGroup = (typeof PALETTE_GROUPS)[number]

/** Everything the editor knows about one type of step. */
export type StepType = {
  type: string
  label: string
  /** On the card and in the library. */
  glyph: LucideIcon
  description: string
  family: Family
  /*
   * The same rules as the server has: a source takes no input, a sink gives no
   * output, a join takes exactly two inputs, a migration stands alone.
   */
  input: boolean
  output: boolean
  /** -1 means the editor sets no limit and leaves it to the server. */
  maxInputs: number
  /** Where the library offers it. A type without a group is shown and edited, and not offered. */
  group?: PaletteGroup
  /** What a step with these settings does, in the few words that fit on its card; '' when they do not say. */
  says?: (config: Record<string, unknown>) => string
  /** The settings of its own. */
  Form?: ComponentType<TypeFormProps>
  /** Its form has the `timeout`, so the shared part must not show another one. */
  ownsTimeout?: true
}
