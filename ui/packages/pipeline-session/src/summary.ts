import type { PipelineNode } from '@brokoli/api'
import { catalogEntry } from './catalog'

/** In one line, what a step does; '' when its settings do not say. */
export const stepSummary = (node: PipelineNode) =>
  catalogEntry(node.type).says?.(node.config ?? {}) ?? ''

/** The second line of a card: what the step does or, until it is set up, its type. */
export const stepLine = (node: PipelineNode) => stepSummary(node) || catalogEntry(node.type).label
