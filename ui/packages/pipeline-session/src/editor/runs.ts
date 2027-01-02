import type { ComponentType } from 'react'
import type { Pipeline } from '@brokoli/api'

/** What each step did in a run, for its card. */
export interface ShownRun {
  statuses: Record<string, string>
  /** In place of what the step is set to do: its rows and its time. */
  lines: Record<string, string>
}

/*
 * How the editor shows runs, when the application brings it along. The editor knows where a run
 * belongs on its page; what a run looks like is the business of the runs page, which draws
 * pipelines with this package and so cannot be imported here. Without it, Run leads to the runs page.
 */
export interface EditorRuns {
  /** A hook: follows a run while it goes on. Null without an id, and until it is there. */
  useRun: (pipelineId: string, runId: string | null) => ShownRun | null
  /** Under the canvas: how the run goes, and its log or that of the chosen step. */
  Panel: ComponentType<{
    pipeline: Pipeline
    runId: string
    step: string | null
    onStep: (id: string | null) => void
    onClose: () => void
  }>
  /** What a step read or made: in the run that is shown, or else in the last one. */
  StepData: ComponentType<{
    pipeline: Pipeline
    runId: string | null
    step: string
    side: 'input' | 'output'
  }>
}
