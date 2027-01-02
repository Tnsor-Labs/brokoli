import type {
  LogEntry,
  NodeRun,
  PipelineEdge,
  PipelineNode,
  Run,
  RunAttribution,
  RunNotice,
  RunWait,
} from '@brokoli/api'
import { formatDateTime, formatDuration, formatNumber, statusMeta, toDate } from '@brokoli/ui'
import { ACTIVE, FAILURE, SUCCESS } from '../keys'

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

const EVENT_LABEL: Record<string, string> = {
  'run.created': 'The run was made',
  'run.queued': 'Waits for its turn',
  'run.claimed': 'A worker took it',
  'run.cancelled': 'Somebody cancelled it',
  'run.parked': 'Waits for something outside',
  'run.woken': 'Goes on',
  'run.terminal': 'The run ended',
  'run.lineage_incomplete': 'What it read and made was recorded only in part',
  'run.file_read': 'Read a file',
  'run.resumed_from_node': 'Started from one step of an earlier run',
  'run.recovery_started': 'The server came back and looked after this run',
  'run.recovery_completed': 'The run was recovered',
  'run.recovery_failed': 'The run could not be recovered',
  'run.recovery_requeued': 'The run starts again after the server came back',
  'attempt.started': 'Started',
  'attempt.completed': 'Succeeded',
  'attempt.failed': 'Failed',
  'attempt.skipped': 'Skipped',
  'retry.scheduled': 'Will try again',
}

/** What an event of a run was, in words. An event that this page does not know keeps its own name. */
export const chronicleLabel = (type: string) =>
  EVENT_LABEL[type] ?? type.replace('.', ' ').replaceAll('_', ' ')

/** What there is to add to it. Empty when its name says it all. */
export function chronicleDetail(event: {
  event_type: string
  payload: Record<string, unknown> | null
}): string {
  const p = event.payload ?? {}
  if (typeof p.error === 'string' && p.error) return splitError(p.error).says
  if (event.event_type === 'run.file_read')
    return (p.file as { path?: string } | undefined)?.path ?? ''
  if (typeof p.backoff_ms === 'number') return `in ${formatDuration(p.backoff_ms)}`
  if (event.event_type === 'run.terminal' && typeof p.status === 'string')
    return statusMeta(p.status).label
  return ''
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

/** The steps in the order they started; those that did not start stay last, in the pipeline's order. */
export function stepsInOrder(run: Run, nodes: PipelineNode[]): { id: string; name: string }[] {
  const attempts = attemptsByNode(run.node_runs)
  const known = new Set(nodes.map((n) => n.id))
  const start = (id: string) => toDate(attempts.get(id)?.[0]?.started_at)?.getTime() ?? Infinity
  return [
    ...nodes.map((n) => ({ id: n.id, name: n.name || n.id })),
    // Steps that the pipeline no longer has: the run used an older version of it.
    ...[...attempts.keys()].filter((id) => !known.has(id)).map((id) => ({ id, name: id })),
  ].sort((a, b) => (start(a.id) === start(b.id) ? 0 : start(a.id) - start(b.id)))
}

/** The step that broke a run: the first one that failed for good. */
export function failedStep(run: Run): NodeRun | undefined {
  // A step that was stopped counts as failed too, and did nothing wrong.
  if (run.status === 'cancelled') return undefined
  return [...primaryAttempts(run.node_runs).values()]
    .filter((nr) => FAILURE.has(nr.status))
    .sort(
      (a, b) => (toDate(a.started_at)?.getTime() ?? 0) - (toDate(b.started_at)?.getTime() ?? 0),
    )[0]
}

/** An error's first line, which says what is wrong, and all that came with it. */
export function splitError(error: string): { says: string; more: string } {
  const at = error.trim().indexOf('\n')
  return at < 0
    ? { says: error.trim(), more: '' }
    : { says: error.trim().slice(0, at), more: error.trim().slice(at + 1) }
}

/** How long a run that succeeds usually takes: the one in the middle. Null with fewer than three to go by. */
export function usualDuration(runs: Run[]): number | null {
  const took = runs
    .filter((r) => SUCCESS.has(r.status))
    .map((r) => runDuration(r, 0))
    .filter((ms): ms is number => ms !== null)
    .sort((a, b) => a - b)
  return took.length < 3 ? null : took[Math.floor(took.length / 2)]
}

/** The rows and the time of each step that has ended, for its card on a graph. */
export function stepLines(run: Run): Record<string, string> {
  return Object.fromEntries(
    [...primaryAttempts(run.node_runs).values()]
      .filter((nr) => !isActive(nr.status))
      .map((nr) => [
        nr.node_id,
        [nr.row_count ? `${formatNumber(nr.row_count)} rows` : '', formatDuration(nr.duration_ms)]
          .filter(Boolean)
          .join(', '),
      ]),
  )
}
