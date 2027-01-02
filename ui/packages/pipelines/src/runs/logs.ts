import type { LogEntry } from '@brokoli/api'

const LEVEL_RANK: Record<string, number> = { debug: 0, info: 1, warning: 2, warn: 2, error: 3 }

export function filterLines(
  lines: LogEntry[],
  by: { step?: string | null; level: string; search: string },
): LogEntry[] {
  const least = LEVEL_RANK[by.level] ?? -1
  const search = by.search.trim().toLowerCase()
  return lines.filter(
    (l) =>
      (!by.step || l.node_id === by.step) &&
      (LEVEL_RANK[l.level] ?? 1) >= least &&
      (!search || l.message.toLowerCase().includes(search)),
  )
}

/** The text in pieces; every second one is a match of the search. */
export function matches(text: string, search: string): string[] {
  const wanted = search.trim().toLowerCase()
  if (!wanted) return [text]
  const out: string[] = []
  const low = text.toLowerCase()
  let from = 0
  // Some letters change their length in lower case. Then the places do not fit, and nothing is marked.
  if (low.length !== text.length) return [text]
  for (let at = low.indexOf(wanted); at >= 0; at = low.indexOf(wanted, from)) {
    out.push(text.slice(from, at), text.slice(at, at + wanted.length))
    from = at + wanted.length
  }
  return [...out, text.slice(from)]
}

export const BLOCK = 200

/** The log in blocks, so a page with 50,000 lines draws only those in sight. */
export function blocks(lines: LogEntry[]): LogEntry[][] {
  const out: LogEntry[][] = []
  for (let i = 0; i < lines.length; i += BLOCK) out.push(lines.slice(i, i + BLOCK))
  return out
}

/** How many rows a block takes on the screen while its lines are not wrapped. */
export const rowsOf = (block: LogEntry[]) =>
  block.reduce((n, l) => n + 1 + (l.message.match(/\n/g)?.length ?? 0), 0)
