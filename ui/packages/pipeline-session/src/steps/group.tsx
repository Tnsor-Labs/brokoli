import { Layers } from 'lucide-react'
import type { StepType } from './step'

// A group runs its inner subgraph once per item of its upstream collection
// (ADR-050 phase 2). It is authored through the SDKs and not offered for adding.
export const group: StepType = {
  type: 'group',
  label: 'Mapped group',
  glyph: Layers,
  description: 'Run a subgraph once per item of an upstream collection',
  family: 'control',
  input: true,
  output: true,
  maxInputs: 1,
}
