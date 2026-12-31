import { useMemo } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { pipelineApi, type PipelineSummaryQuery, type WorkspaceChange } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import { keys, useThrottledActivity } from '@brokoli/pipelines'

/*
 * What needs a person (Home): pipelines whose latest run failed, and
 * changes waiting for a decision. The sidebar counts the same things, from
 * the same queries, so the number by Home is what Home shows.
 */

/** The pipelines whose latest run failed, newest failure first. More than a screen of them is a list to look through on Pipelines. */
const failing: PipelineSummaryQuery = {
  page: 1,
  page_size: 25,
  last_run: 'failing',
  sort: 'last_run',
}

/** Open changes, the ones that can still be applied first. */
export function changesToReview(changes: WorkspaceChange[]): WorkspaceChange[] {
  return changes
    .filter((c) => c.status === 'open')
    .sort((a, b) => Number(a.stale) - Number(b.stale))
}

/** Reads the pipelines again as runs start and end. The shell calls it once, for the sidebar and Home. */
export function useFollowRuns() {
  const queryClient = useQueryClient()
  useThrottledActivity(() => void queryClient.invalidateQueries({ queryKey: keys.summary }), 5_000)
}

export function useNeedsYou() {
  const session = useSession()
  const enabled = session.status === 'authenticated'
  const summary = useQuery({
    queryKey: keys.summaryPage(failing),
    queryFn: ({ signal }) => pipelineApi.summaryPage(failing, signal),
    enabled,
    refetchInterval: 60_000,
  })
  const changes = useQuery({
    queryKey: ['changes', 'workspace', 'open'],
    queryFn: () => pipelineApi.workspaceChanges('open'),
    enabled,
    refetchInterval: 60_000,
    retry: false,
  })
  return useMemo(() => {
    const failed = summary.data?.items ?? []
    const failedTotal = summary.data?.total ?? 0
    const review = changesToReview(changes.data ?? [])
    return {
      failed,
      failedTotal,
      changes: review,
      ready: !summary.isPending && !changes.isPending,
      errors: [summary.isError && 'runs', changes.isError && 'changes'].filter(Boolean) as string[],
      total: failedTotal + review.length,
    }
  }, [
    summary.data,
    summary.isPending,
    summary.isError,
    changes.data,
    changes.isPending,
    changes.isError,
  ])
}
