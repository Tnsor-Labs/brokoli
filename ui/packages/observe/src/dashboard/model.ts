import type { DashboardRun, DeadLetter } from '@brokoli/api'
import { toDate } from '@brokoli/ui'

const time = (s: string | undefined | null) => toDate(s)?.getTime() ?? 0

export function firstLine(text: string | undefined | null, max = 160): string {
  const line = (text ?? '').split('\n', 1)[0].trim()
  return line.length > max ? `${line.slice(0, max - 1)}…` : line
}

/**
 * Share of finished runs that succeeded, rounded down so a single failure
 * never displays as 100%. Null when nothing finished: that is "no data",
 * not "perfect". The server's own rate counts in-flight and cancelled runs
 * as failures and reports 100 for an empty window, so it is not used.
 */
export function finishedRate(success: number, failed: number): number | null {
  const finished = success + failed
  return finished > 0 ? Math.floor((success * 100) / finished) : null
}

export type RunGroup = { pipelineId: string; name: string; runs: DashboardRun[] }

/** Recent runs grouped by pipeline, ordered by each pipeline's newest run. */
export function groupRecent(
  runs: DashboardRun[],
  limit: number,
): { groups: RunGroup[]; hidden: number } {
  const byPipeline = new Map<string, RunGroup>()
  for (const run of runs) {
    const group = byPipeline.get(run.pipeline_id)
    if (group) group.runs.push(run)
    else
      byPipeline.set(run.pipeline_id, {
        pipelineId: run.pipeline_id,
        name: run.pipeline_name || run.pipeline_id,
        runs: [run],
      })
  }
  const all = [...byPipeline.values()]
  return { groups: all.slice(0, limit), hidden: Math.max(0, all.length - limit) }
}

export type DeadLetterGroup = {
  key: string
  pipelineId: string
  pipelineName: string
  nodeName: string
  error: string
  fullError: string
  ids: string[]
  newest: string
}

/** Dead letters with the same pipeline, node and first error line are one group. */
export function groupDeadLetters(entries: DeadLetter[]): DeadLetterGroup[] {
  const groups = new Map<string, DeadLetterGroup>()
  for (const e of entries) {
    const error = firstLine(e.error, 90)
    const key = `${e.pipeline_id}|${e.node_name}|${error}`
    const group = groups.get(key)
    if (group) {
      group.ids.push(e.id)
      if (time(e.created_at) > time(group.newest)) group.newest = e.created_at
    } else {
      groups.set(key, {
        key,
        pipelineId: e.pipeline_id,
        pipelineName: e.pipeline_name || e.pipeline_id,
        nodeName: e.node_name,
        error,
        fullError: e.error,
        ids: [e.id],
        newest: e.created_at,
      })
    }
  }
  return [...groups.values()].sort((a, b) => time(b.newest) - time(a.newest))
}
