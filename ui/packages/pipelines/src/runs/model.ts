import type {
  LogEntry,
  NodeRun,
  PipelineEdge,
  Run,
  RunAttribution,
  RunNotice,
  RunWait,
} from '@brokoli/api'
import { formatDateTime, toDate } from '@brokoli/ui'
import { ACTIVE } from '../keys'

export const isActive = (status: string | undefined | null) =>
  ACTIVE.has((status ?? '').toLowerCase())

// Run statuses a node-scoped re-run accepts: each left a settled set of node
// outcomes behind, which is what "re-run from here" reuses upstream. Mirrors the
// engine's gate (running/pending/waiting are in flight; blocked/skipped never
// executed).
const RERUNNABLE = new Set(['success', 'failed', 'cancelled'])
export const canRerunStatus = (status: string | undefined | null) =>
  RERUNNABLE.has((status ?? '').toLowerCase())

/**
 * The chosen node and everything transitively downstream of it — the exact set
 * "re-run from a node" re-executes. A breadth-first walk over the pipeline edges
 * following their direction, mirroring the engine's descendant closure: edges
 * with an endpoint outside the node set are skipped, and the visited set both
 * dedupes a diamond and terminates a cycle. The returned set includes the
 * chosen node itself.
 */
export function descendantClosure(
  nodeId: string,
  edges: PipelineEdge[],
  nodeIds: Set<string>,
): Set<string> {
  const adjacency = new Map<string, string[]>()
  for (const e of edges) {
    if (!nodeIds.has(e.from) || !nodeIds.has(e.to)) continue
    const outgoing = adjacency.get(e.from)
    if (outgoing) outgoing.push(e.to)
    else adjacency.set(e.from, [e.to])
  }
  const seen = new Set<string>()
  const queue: string[] = [nodeId]
  while (queue.length) {
    const current = queue.shift()!
    if (seen.has(current)) continue
    seen.add(current)
    for (const next of adjacency.get(current) ?? []) if (!seen.has(next)) queue.push(next)
  }
  return seen
}

const WAIT_LABEL: Record<string, string> = {
  file_exists: 'waits for a file',
  http: 'waits for a web address to answer',
  interval_elapsed: 'waits for its data interval to end',
  pipeline: 'waits for another pipeline to succeed',
  child_run: 'waits for the pipeline it called',
  turn: 'waits for the runs before it to end',
}

/** What a node waits for and until when, to be read after the node's name. */
export function waitLabel(w: RunWait): string {
  const items = w.items ? ` (${w.items} item${w.items === 1 ? '' : 's'})` : ''
  const what = `${WAIT_LABEL[w.condition] ?? 'waits'}${items}${w.message ? `: ${w.message}` : ''}`
  if (!w.gives_up_at) return `${what}.`
  const next = w.next_look_at ? `Looks again at ${formatDateTime(w.next_look_at)}, gives` : 'Gives'
  return `${what}. ${next} up at ${formatDateTime(w.gives_up_at)}.`
}

const TRIGGER_KIND_LABEL: Record<string, string> = {
  schedule: 'a schedule',
  webhook: 'a webhook',
  dependency: 'a dependency',
  backfill: 'a backfill',
  api_token: 'an API token',
  retry: 'a retry',
}

/** Who or what started the run, in words: a person's name, or the mechanism. Null when not recorded. */
export function triggeredByLabel(t: RunAttribution | null | undefined): string | null {
  if (!t) return null
  if (t.kind === 'user') return t.user_name || 'a user'
  if (t.kind === 'api_token') return t.token_name ? `${t.token_name} (API token)` : 'an API token'
  if (t.kind === 'agent') {
    const agent = t.user_name ? `agent ${t.user_name}` : 'an agent'
    return t.on_behalf_of ? `${agent}, for ${t.on_behalf_of}` : agent
  }
  return TRIGGER_KIND_LABEL[t.kind] ?? t.kind
}

/** The latest attempt of each node: the one that decided the node's outcome. */
export function primaryAttempts(nodeRuns: NodeRun[] | null | undefined): Map<string, NodeRun> {
  const out = new Map<string, NodeRun>()
  for (const nr of nodeRuns ?? []) {
    const seen = out.get(nr.node_id)
    if (!seen || (nr.attempt ?? 0) >= (seen.attempt ?? 0)) out.set(nr.node_id, nr)
  }
  return out
}

export function attemptsByNode(nodeRuns: NodeRun[] | null | undefined): Map<string, NodeRun[]> {
  const out = new Map<string, NodeRun[]>()
  for (const nr of nodeRuns ?? []) out.set(nr.node_id, [...(out.get(nr.node_id) ?? []), nr])
  for (const list of out.values()) list.sort((a, b) => (a.attempt ?? 0) - (b.attempt ?? 0))
  return out
}

export function nodeStatuses(run: Run | undefined): Record<string, string> {
  return Object.fromEntries([...primaryAttempts(run?.node_runs)].map(([id, nr]) => [id, nr.status]))
}

export function totalRows(run: Run | undefined) {
  let sum = 0
  for (const nr of primaryAttempts(run?.node_runs).values()) sum += nr.row_count || 0
  return sum
}

export function runDuration(
  run: Pick<Run, 'started_at' | 'finished_at' | 'status'>,
  now: number,
): number | null {
  const start = toDate(run.started_at)
  if (!start) return null
  const end = toDate(run.finished_at)
  if (end) return end.getTime() - start.getTime()
  return isActive(run.status) ? now - start.getTime() : null
}

/*
 * Merges the live log tail into the history already on screen.
 *
 * The live key holds only the newest 200 lines with second-precision
 * timestamps and four fields, so replacing the history with it (what the
 * Svelte page did) cut long runs down to their last 200 lines and, for an
 * evicted run, blanked the view. Here the tail is matched against what is
 * displayed by (second, node, level, message) as a multiset: lines already
 * shown are consumed, anything left over is new and appended.
 */
export type LiveLine = { node_id?: string; level?: string; message?: string; timestamp?: string }

function signature(e: { timestamp?: string; node_id?: string; level?: string; message?: string }) {
  const t = toDate(e.timestamp)
  return `${t ? Math.floor(t.getTime() / 1000) : e.timestamp}|${e.node_id ?? ''}|${e.level ?? ''}|${e.message ?? ''}`
}

export function mergeLiveTail(
  shown: LogEntry[],
  tail: LiveLine[] | null | undefined,
  runId: string,
): LogEntry[] {
  if (!tail?.length) return shown
  const counts = new Map<string, number>()
  // Only the newest part of the history can overlap the tail.
  for (const e of shown.slice(-tail.length - 50))
    counts.set(signature(e), (counts.get(signature(e)) ?? 0) + 1)
  const fresh: LogEntry[] = []
  for (const line of tail) {
    const s = signature(line)
    const c = counts.get(s) ?? 0
    if (c > 0) counts.set(s, c - 1)
    else
      fresh.push({
        run_id: runId,
        node_id: line.node_id ?? '',
        level: line.level ?? 'info',
        message: line.message ?? '',
        timestamp: line.timestamp ?? '',
      })
  }
  return fresh.length ? [...shown, ...fresh] : shown
}

export function chronicleLabel(eventType: string) {
  return eventType
    .replace(/^run\./, '')
    .replace(/^attempt\./, 'attempt ')
    .replace(/^retry\./, 'retry ')
    .replaceAll('_', ' ')
}

export function chronicleDetail(event: {
  event_type: string
  payload: Record<string, unknown> | null
}) {
  const p = event.payload ?? {}
  if (typeof p.error === 'string' && p.error) return p.error
  if (event.event_type === 'run.file_read')
    return `Read ${(p.file as { path?: string } | undefined)?.path ?? 'a file'}`
  if (typeof p.backoff_ms === 'number') return `Waiting ${p.backoff_ms}ms before the next attempt`
  if (typeof p.status === 'string' && p.status) return `Outcome recorded as ${p.status}`
  if (event.event_type === 'run.recovery_started')
    return 'The server began recovering this run after a restart'
  if (event.event_type === 'run.recovery_completed') return 'Recovery finished'
  return 'Execution fact recorded'
}

/** Where telling an agent about a run stands, in words. */
export function noticeLabel(n: Pick<RunNotice, 'status' | 'reason'>): string {
  switch (n.status) {
    case 'delivered':
      return 'told'
    case 'pending':
      return 'being told'
    case 'failed':
      return 'could not be reached'
    case 'expired':
      return 'did not read it in time'
    case 'skipped':
      return n.reason ? `not told: ${n.reason}` : 'not told'
    default:
      return n.status
  }
}
