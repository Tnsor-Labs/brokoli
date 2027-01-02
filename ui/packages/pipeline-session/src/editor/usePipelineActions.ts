import { useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { useNavigate } from 'react-router-dom'
import {
  ApiError,
  downloadText,
  pipelineApi,
  shortId,
  type DryRunResponse,
  type Pipeline,
} from '@brokoli/api'
import { errorMessage, useToast } from '@brokoli/ui'
import { buildSavePayload } from '../document'
import type { GitSave } from './EditorPage'
import type { useDocument } from './useDocument'

/** Same key the pipelines package uses, so the runs page and the editor share one cached copy. */
export const pipelineKey = (id: string) => ['pipeline', id] as const

export type Busy = null | 'save' | 'publish' | 'run' | 'preview' | 'clone'
export type Banner = { tone: 'danger' | 'warning' | 'success'; title: string; body?: string }

/** What the editor asks the server to do with the pipeline. */
export function usePipelineActions({
  pipelineId,
  document: { docRef, revision, saved, reset, dirty },
  deployed,
  readonly,
  viaGit,
  gitSave,
  notReady,
  onStarted,
}: {
  pipelineId: string
  document: ReturnType<typeof useDocument>
  /** The pipeline as the server has it. */
  deployed?: Pipeline
  readonly: boolean
  viaGit: boolean
  gitSave?: GitSave
  /** The names of the steps that will not run as they are. */
  notReady: string[]
  /** Shows the run that was started. Without it, the page of the runs does. */
  onStarted?: (runId: string) => void
}) {
  const toast = useToast()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [busy, setBusy] = useState<Busy>(null)
  const [banner, setBanner] = useState<Banner | null>(null)
  const [preview, setPreview] = useState<DryRunResponse | null>(null)

  const fail = (title: string, e: unknown) =>
    setBanner({ tone: 'danger', title, body: errorMessage(e) })
  const refreshLists = () =>
    void queryClient.invalidateQueries({ queryKey: ['pipelines', 'summary'] })

  /** The saved pipeline, or null with the reason in the banner. */
  const store = async ({
    quiet,
    draft,
  }: { quiet?: boolean; draft?: boolean } = {}): Promise<Pipeline | null> => {
    const current = docRef.current
    if (!current || readonly) return null
    setBanner(null)
    const title = draft === false ? 'Not published yet' : 'The pipeline was not saved'
    try {
      const payload = buildSavePayload(current.pipeline, current.nodes, current.edges)
      if (viaGit && gitSave) {
        const told = await gitSave.save(pipelineId, payload)
        if (deployed) reset(deployed)
        setBanner({ tone: 'success', title: told.title, body: told.body })
        return null
      }
      const at = revision.current
      const server = await pipelineApi.update(
        pipelineId,
        draft === undefined ? payload : { ...payload, draft },
      )
      saved(server, at)
      queryClient.setQueryData(pipelineKey(pipelineId), server)
      refreshLists()
      setBanner(null)
      if (!quiet) toast.success('Pipeline saved')
      return server
    } catch (e) {
      // The server names the same steps, by id and in the words of its settings.
      const why =
        notReady.length && e instanceof ApiError && e.status === 400
          ? `${new Intl.ListFormat('en').format(notReady)} ${notReady.length === 1 ? 'is' : 'are'} not ready. Problems, under the canvas, says what is missing.`
          : e
      fail(viaGit ? 'The change was not proposed' : title, why)
      return null
    }
  }

  const during = (kind: NonNullable<Busy>, work: () => Promise<unknown>) => async () => {
    setBusy(kind)
    try {
      await work()
    } finally {
      setBusy(null)
    }
  }

  const upToDate = async () => {
    if (!dirty) return true
    if (viaGit) {
      // Running or previewing uses the pipeline as deployed: an edit of a
      // Git-managed pipeline is not saved by doing them.
      setBanner({
        tone: 'warning',
        title: 'Your edits are not part of the deployed pipeline',
        body: `${gitSave?.label ?? 'Save'} them, or undo them, first.`,
      })
      return false
    }
    return Boolean(await store({ quiet: true }))
  }

  return {
    busy,
    banner,
    dismiss: () => setBanner(null),
    preview,
    closePreview: () => setPreview(null),
    save: during('save', () => store()),
    publish: during('publish', async () => {
      if (await store({ quiet: true, draft: false }))
        toast.success('Published', 'The pipeline can run now, and its schedule is active.')
    }),
    run: during('run', async () => {
      if (!(await upToDate())) return
      try {
        const run = await pipelineApi.run(pipelineId)
        setPreview(null)
        void queryClient.invalidateQueries({ queryKey: [...pipelineKey(pipelineId), 'runs'] })
        if (onStarted) return onStarted(run.id)
        toast.success('Run started', `Run ${shortId(run.id)} is ${run.status}.`)
        navigate(
          `/pipelines/${encodeURIComponent(pipelineId)}/runs?run=${encodeURIComponent(run.id)}`,
        )
      } catch (e) {
        fail('The run did not start', e)
      }
    }),
    runPreview: during('preview', async () => {
      if (!(await upToDate())) return
      try {
        setPreview(await pipelineApi.dryRun(pipelineId))
      } catch (e) {
        fail('Preview could not run', e)
      }
    }),
    clone: during('clone', async () => {
      if (dirty && !viaGit && !(await store({ quiet: true }))) return
      try {
        const copy = await pipelineApi.clone(pipelineId)
        refreshLists()
        toast.success(`Duplicated as "${copy.name}"`)
        navigate(`/pipelines/${encodeURIComponent(copy.id)}/edit`)
      } catch (e) {
        fail('The pipeline was not duplicated', e)
      }
    }),
    download: async () => {
      try {
        const file = await pipelineApi.exportYaml(pipelineId)
        downloadText(file.filename, file.text, 'application/x-yaml')
      } catch (e) {
        toast.error('Export failed', e)
      }
    },
  }
}
