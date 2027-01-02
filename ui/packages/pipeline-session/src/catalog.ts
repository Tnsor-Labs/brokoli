import { Puzzle } from 'lucide-react'
import type { PipelineNode } from '@brokoli/api'
import { STEPS as CATALOG } from './steps'
import { PALETTE_GROUPS, type Family, type StepType as CatalogEntry } from './steps/step'

export { CATALOG, PALETTE_GROUPS, type CatalogEntry, type Family }

const BY_TYPE = new Map(CATALOG.map((e) => [e.type, e]))

/** The groups of steps for a search, without the types the server refuses and those `fits` turns down. */
export function paletteGroups(
  query: string,
  hidden: ReadonlySet<string> = new Set(),
  fits: (entry: CatalogEntry) => boolean = () => true,
) {
  const q = query.trim().toLowerCase()
  return PALETTE_GROUPS.map((group) => ({
    group,
    items: CATALOG.filter(
      (e) =>
        e.group === group &&
        !hidden.has(e.type) &&
        fits(e) &&
        (!q || `${e.label} ${e.description} ${e.type}`.toLowerCase().includes(q)),
    ),
  })).filter((g) => g.items.length)
}

function humanize(type: string) {
  return type.replaceAll('_', ' ').replace(/^\w/, (c) => c.toUpperCase())
}

/** Unknown types come from plugins or enterprise executors; the server decides what they accept. */
export function catalogEntry(type: string): CatalogEntry {
  return (
    BY_TYPE.get(type) ?? {
      type,
      label: humanize(type),
      glyph: Puzzle,
      description: 'Provided by a plugin or extension',
      family: 'integration',
      input: true,
      output: true,
      maxInputs: -1,
    }
  )
}

/** Ports for a concrete node. A task node takes one connection for each input its interface declares (ADR-032). */
export function portsFor(node: PipelineNode) {
  const entry = catalogEntry(node.type)
  if (node.type === 'task') {
    const inputs = (node.interface as { inputs?: Record<string, unknown> } | undefined)?.inputs
    const maxInputs = Object.keys(inputs ?? {}).length
    return { input: maxInputs > 0, output: true, maxInputs }
  }
  return { input: entry.input, output: entry.output, maxInputs: entry.maxInputs }
}

export const FAMILY_COLOR: Record<Family, string> = {
  source: 'var(--bk-color-tax-source)',
  processing: 'var(--bk-color-tax-processing)',
  output: 'var(--bk-color-tax-output)',
  integration: 'var(--bk-color-tax-integration)',
  migration: 'var(--bk-color-tax-migration)',
  control: 'var(--bk-color-tax-control)',
}
