import type { DashboardRun, PipelineSummaryQuery } from '@brokoli/api'
import { durationBetween } from '@brokoli/ui'

export const keys = {
  /** Also the start of every page's key, so what makes this stale makes them stale. */
  summary: ['pipelines', 'summary'] as const,
  summaryPage: (query: PipelineSummaryQuery) => ['pipelines', 'summary', query] as const,
  scheduler: ['scheduler', 'status'] as const,
  templates: ['templates'] as const,
  pipeline: (id: string) => ['pipeline', id] as const,
  runs: (id: string) => ['pipeline', id, 'runs'] as const,
  lastRun: (id: string) => ['pipeline', id, 'runs', 'last'] as const,
  plan: (id: string) => ['pipeline', id, 'plan'] as const,
  grid: (id: string, runs: number) => ['pipeline', id, 'grid', runs] as const,
  run: (runId: string) => ['run', runId] as const,
  runLogs: (runId: string) => ['run', runId, 'logs'] as const,
  runEvents: (runId: string) => ['run', runId, 'events'] as const,
  runInstances: (runId: string) => ['run', runId, 'instances'] as const,
  runProvenance: (runId: string) => ['run', runId, 'provenance'] as const,
  runAgents: (runId: string) => ['run', runId, 'agents'] as const,
  nodePreview: (runId: string, nodeId: string) => ['run', runId, 'preview', nodeId] as const,
  nodeProfile: (runId: string, nodeId: string) => ['run', runId, 'profile', nodeId] as const,
  schedule: (input: string, zone: string) => ['schedule', input, zone] as const,
  nodeStats: (id: string) => ['pipeline', id, 'node-stats'] as const,
}

/** The pipelines whose latest run failed, newest failure first, for Home and the dashboard. More than a screen of them is a list to look through on Pipelines. */
export const failingPipelines: PipelineSummaryQuery = {
  page: 1,
  page_size: 25,
  last_run: 'failing',
  sort: 'last_run',
}

export const paths = {
  list: '/pipelines',
  runs: (id: string, runId?: string) =>
    `/pipelines/${encodeURIComponent(id)}/runs${runId ? `?run=${encodeURIComponent(runId)}` : ''}`,
  editor: (id: string, step?: string) =>
    `/pipelines/${encodeURIComponent(id)}/edit${step ? `?step=${encodeURIComponent(step)}` : ''}`,
  grid: (id: string) => `/pipelines/${encodeURIComponent(id)}/grid`,
  change: (id: string, changeId: string) =>
    `/pipelines/${encodeURIComponent(id)}/changes/${encodeURIComponent(changeId)}`,
  timeline: (id: string, runId: string) =>
    `/pipelines/${encodeURIComponent(id)}/runs/${encodeURIComponent(runId)}/gantt`,
}

/** Status groups shared by the list, the runs page and the grid. */
export const SUCCESS = new Set(['success', 'succeeded', 'completed'])
export const FAILURE = new Set(['failed', 'error', 'timeout'])
export const ACTIVE = new Set(['running', 'pending', 'queued', 'waiting', 'retrying'])

/** How long a run of the dashboard took, or has been going, in milliseconds. Its timestamps have whole seconds only, so the server sends the duration of a finished one. */
export function listedDuration(run: DashboardRun, now: number): number | null {
  if (run.finished_at) return run.duration_ms ?? durationBetween(run.started_at, run.finished_at)
  return ACTIVE.has(run.status.toLowerCase()) ? durationBetween(run.started_at, null, now) : null
}
