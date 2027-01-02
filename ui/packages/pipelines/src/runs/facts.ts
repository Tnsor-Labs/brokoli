import type { DatasetFact, NodeProvenance } from '@brokoli/api'

export type StepFacts = {
  id: string
  read: DatasetFact[]
  made: DatasetFact[]
  relations: { name: string; model: string }[]
}

export function stepFacts(p: NodeProvenance): StepFacts {
  return {
    id: p.node_id,
    read: p.inputs ?? [],
    made: p.output ? [p.output] : (p.outputs ?? []),
    relations: p.relations ?? [],
  }
}

/** True or false when both were stored, and null when nobody can say: a missing digest is not "the same". */
export function sameData(a: DatasetFact | undefined, b: DatasetFact | undefined): boolean | null {
  if (!a?.digest || !b?.digest || a.format !== b.format) return null
  return a.digest === b.digest
}

/** The columns that a step added and dropped. Null when one side has none recorded. */
export function columnChanges(f: StepFacts): { added: string[]; dropped: string[] } | null {
  const before = new Set(f.read.flatMap((d) => d.columns ?? []))
  const after = new Set(f.made.flatMap((d) => d.columns ?? []))
  if (!before.size || !after.size) return null
  return {
    added: [...after].filter((c) => !before.has(c)),
    dropped: [...before].filter((c) => !after.has(c)),
  }
}

/** The same dataset in another run: what the same step made under the same name. */
export function counterpart(
  other: Map<string, StepFacts>,
  step: string,
  fact: DatasetFact,
): DatasetFact | undefined {
  return other.get(step)?.made.find((d) => (d.port ?? '') === (fact.port ?? ''))
}

/** What changed in a dataset since another run, in words. Empty when there is nothing to compare. */
export function sinceThen(now: DatasetFact, then: DatasetFact | undefined): string {
  if (!then) return ''
  if (sameData(now, then)) return 'The same data'
  const rows = now.row_count - then.row_count
  const parts: string[] = []
  if (rows)
    parts.push(
      `${Math.abs(rows).toLocaleString()} ${rows > 0 ? 'more' : 'fewer'} ${Math.abs(rows) === 1 ? 'row' : 'rows'}`,
    )
  const had = new Set(then.columns ?? [])
  const has = new Set(now.columns ?? [])
  if (had.size && has.size) {
    const added = [...has].filter((c) => !had.has(c))
    const gone = [...had].filter((c) => !has.has(c))
    if (added.length) parts.push(`new: ${added.join(', ')}`)
    if (gone.length) parts.push(`gone: ${gone.join(', ')}`)
  }
  if (parts.length) return parts.join('; ')
  return sameData(now, then) === false ? 'As many rows, other values' : 'As many rows'
}
