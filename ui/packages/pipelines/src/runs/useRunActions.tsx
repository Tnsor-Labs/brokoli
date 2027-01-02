import { useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { pipelineApi, runApi, shortId, type Pipeline, type Run } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import { ConfirmDialog, formatNumber, useToast } from '@brokoli/ui'
import { keys } from '../keys'
import { canRerunStatus, descendantClosure, isActive } from './model'

/*
 * What can be done with a run: go on where it failed, run again, run again from one step, cancel.
 * `can` says which of them the page offers; `dialog` is the question that is open, if one is.
 */
export function useRunActions({ pipeline, run, onSelectRun }: { pipeline: Pipeline; run: Run | undefined; onSelectRun: (id: string) => void }) {
  const session = useSession()
  const queryClient = useQueryClient()
  const toast = useToast()
  const [busy, setBusy] = useState<'resume' | 'again' | null>(null)
  const [asking, setAsking] = useState<{ cancel: true } | { from: string } | null>(null)
  const name = (id: string) => pipeline.nodes.find((n) => n.id === id)?.name || id

  const refresh = (id: string) => {
    void queryClient.invalidateQueries({ queryKey: keys.run(id) })
    void queryClient.invalidateQueries({ queryKey: keys.runs(pipeline.id) })
  }
  const start = async (kind: 'resume' | 'again', make: () => Promise<{ id: string }>, done: string, failed: string, says: (id: string) => string) => {
    setBusy(kind)
    try {
      const next = await make()
      toast.success(done, says(shortId(next.id)))
      refresh(run!.id)
      onSelectRun(next.id)
    } catch (e) {
      toast.error(failed, e)
    } finally {
      setBusy(null)
    }
  }

  const after = asking && 'from' in asking ? descendantClosure(asking.from, pipeline.edges, new Set(pipeline.nodes.map((n) => n.id))).size - 1 : 0
  const dialog = !run || !asking ? null : 'cancel' in asking ? (
    <ConfirmDialog
      title="Cancel this run?"
      tone="danger"
      confirmLabel="Cancel run"
      cancelLabel="Keep running"
      onCancel={() => setAsking(null)}
      onConfirm={async () => {
        await runApi.cancel(run.id)
        toast.success('Cancellation requested', 'The run stops at the next safe point.')
        setAsking(null)
        refresh(run.id)
      }}
    >
      <p>Steps that are running are stopped and the run is marked cancelled. What finished steps wrote stays where it is.</p>
    </ConfirmDialog>
  ) : (
    <ConfirmDialog
      title={`Run again from ${name(asking.from)}?`}
      confirmLabel="Run from here"
      onCancel={() => setAsking(null)}
      // No try/catch: the dialog shows an error itself and stays open.
      onConfirm={async () => {
        const next = await runApi.resume(run.id, asking.from)
        toast.success(`Running from ${name(asking.from)}`, `It is run ${shortId(next.id)}. This run stays as it is.`)
        refresh(run.id)
        setAsking(null)
        onSelectRun(next.id)
      }}
    >
      <p>
        This starts a <strong>new run</strong> of {name(asking.from)}
        {after > 0 ? ` and the ${formatNumber(after)} ${after === 1 ? 'step' : 'steps'} after it` : ''}. What the steps before it made is used again. This run is left exactly as it is.
      </p>
    </ConfirmDialog>
  )

  const over = Boolean(run) && !isActive(run!.status)
  return {
    busy,
    dialog,
    can: {
      cancel: Boolean(run) && !over && session.can('runs.cancel'),
      resume: run?.status === 'failed' && session.can('runs.resume'),
      again: over && session.can('pipelines.run') && !pipeline.draft,
      from: (step: string) => session.can('runs.resume') && canRerunStatus(run?.status) && pipeline.nodes.some((n) => n.id === step),
    },
    cancel: () => setAsking({ cancel: true }),
    from: (step: string) => setAsking({ from: step }),
    resume: () => start('resume', () => runApi.resume(run!.id), 'Resumed as a new run', 'The run could not be resumed', (id) => `It is run ${id}. What succeeded is used again.`),
    again: () =>
      start(
        'again',
        () => pipelineApi.run(pipeline.id, run!.params && Object.keys(run!.params).length ? run!.params : undefined),
        'Run started',
        'The run did not start',
        (id) => `Run ${id} uses the pipeline as it is now${run!.params ? ' and the same parameters' : ''}.`,
      ),
  }
}
