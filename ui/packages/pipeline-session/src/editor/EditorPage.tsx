import { useCallback, useEffect, useRef, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useBlocker, useNavigate, useSearchParams } from 'react-router-dom'
import { ReactFlowProvider } from '@xyflow/react'
import { Copy, CopyPlus, GitPullRequestArrow, Plus, Trash2 } from 'lucide-react'
import { ApiError, pipelineApi, type Pipeline } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import { Button, Callout, ConfirmDialog, LoadingCanvas, cx, errorMessage, useToast } from '@brokoli/ui'
import { disabledNodeMessage, useDisabledNodeTypes, useHiddenNodeTypes } from '../capabilities'
import { buildSavePayload } from '../document'
import { NodeInspector } from '../forms/NodeInspector'
import { CodeViewModal } from '../panels/CodeViewModal'
import { Palette } from '../panels/Palette'
import { PreviewPanel } from '../panels/PreviewPanel'
import { SettingsDrawer } from '../panels/SettingsDrawer'
import { StatusBar } from '../panels/StatusBar'
import { VersionsPanel } from '../panels/VersionsPanel'
import { Canvas, type CanvasHandle } from './Canvas'
import { editMode } from './editMode'
import { Questions } from './Questions'
import type { EditorRuns } from './runs'
import { Toolbar } from './Toolbar'
import { useChecks } from './useChecks'
import { useDocument } from './useDocument'
import { useGraph } from './useGraph'
import { pipelineKey, usePipelineActions } from './usePipelineActions'
import { useShortcuts } from './useShortcuts'
import './editor.css'

/**
 * How an application saves a pipeline managed in Git, when it has a way
 * to: for instance by proposing the edit to the pipeline's repository.
 * Without one, such a pipeline is read only in the editor.
 */
export interface GitSave {
  /** The save button's label, e.g. "Propose change". */
  label: string
  /** What the editor says about saving, shown while editing. */
  hint: string
  /**
   * Saves the edited pipeline. Resolves with what to tell the person; the
   * editor then goes back to the pipeline as it is, since the change is
   * not applied by saving. Rejects with the reason it was not saved.
   */
  save: (pipelineId: string, pipeline: Pipeline) => Promise<{ title: string; body?: string }>
}

export function PipelineEditorPage({
  ...props
}: {
  pipelineId: string
  gitSave?: GitSave
  runs?: EditorRuns
}) {
  return (
    <ReactFlowProvider>
      <Editor {...props} />
    </ReactFlowProvider>
  )
}

/** For an editor without runs: no run is ever shown. */
const useNoRun = () => null

function Editor({ pipelineId, gitSave, runs }: { pipelineId: string; gitSave?: GitSave; runs?: EditorRuns }) {
  const session = useSession()
  const toast = useToast()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const loaded = useQuery({
    queryKey: pipelineKey(pipelineId),
    queryFn: () => pipelineApi.get(pipelineId),
    staleTime: Infinity,
    refetchOnWindowFocus: false,
  })
  const document = useDocument(loaded.data)
  const { doc, change, undo, redo, reset, dirty, canUndo, canRedo } = document
  const disabledTypes = useDisabledNodeTypes()
  const hiddenTypes = useHiddenNodeTypes()
  const canvas = useRef<CanvasHandle>(null)

  const [showVersions, setShowVersions] = useState(false)
  const [showSettings, setShowSettings] = useState(false)
  const [showCode, setShowCode] = useState(false)
  const [confirmClone, setConfirmClone] = useState(false)
  /** Null until the pipeline is there: an empty one opens with the library, and then it stays until it is closed. */
  const [library, setLibrary] = useState<boolean | null>(null)

  const pipeline = doc?.pipeline
  // Saving a pipeline managed in Git hands the edit to the application
  // (gitSave); nothing is written here.
  const { readonlyReason, viaGit } = pipeline
    ? editMode({
        managedInGit: pipeline.source === 'git',
        generated: pipeline.source === 'generated',
        canEdit: session.can('pipelines.edit'),
        hasGitSave: Boolean(gitSave),
      })
    : { readonlyReason: '', viaGit: false }
  const readonly = Boolean(readonlyReason)

  const { issues, state: checkState, again: checkAgain } = useChecks(doc, disabledTypes)
  const types = new Map(doc?.nodes.map((n) => [n.id, n.type]))
  // The run on the canvas is in the address, so it is still there after a reload.
  const [address, setAddress] = useSearchParams()
  const shownId = runs ? address.get('run') : null
  const showRun = (id: string | null) =>
    setAddress(
      (p) => {
        if (id) p.set('run', id)
        else p.delete('run')
        return p
      },
      { replace: true },
    )
  const useRun = runs?.useRun ?? useNoRun
  const shown = useRun(pipelineId, shownId)
  const cardData = useCallback(
    (id: string) => ({
      issue: issues.get(id),
      disabled: disabledTypes.has(types.get(id) ?? ''),
      status: shown?.statuses[id],
      did: shown?.lines[id],
    }),
    [issues, disabledTypes, shown], // eslint-disable-line react-hooks/exhaustive-deps -- issues change with the steps
  )
  const graph = useGraph({
    document,
    readonly,
    layoutIsSaved: !viaGit,
    cardData,
    statuses: shown?.statuses,
    onProblem: toast.warning,
    start: address.get('step'),
  })
  const notReady = (doc?.nodes ?? []).filter((n) => issues.get(n.id)?.errors.length).map((n) => n.name)
  const actions = usePipelineActions({ pipelineId, document, deployed: loaded.data, readonly, viaGit, gitSave, notReady, onStarted: runs && showRun })
  const { selection } = graph

  // Warn before closing the tab or reloading with unsaved work.
  useEffect(() => {
    if (!dirty) return
    const onBeforeUnload = (e: BeforeUnloadEvent) => e.preventDefault()
    window.addEventListener('beforeunload', onBeforeUnload)
    return () => window.removeEventListener('beforeunload', onBeforeUnload)
  }, [dirty])
  const blocker = useBlocker(
    ({ currentLocation, nextLocation }) => dirty && currentLocation.pathname !== nextLocation.pathname,
  )

  useShortcuts({
    save: () => !readonly && void actions.save(),
    undo,
    redo,
    remove: graph.remove,
    duplicate: graph.duplicate,
    copy: graph.copy,
    paste: () => graph.paste(),
    selectAll: graph.selectAll,
    clear: graph.clear,
  })

  if (loaded.isError)
    return (
      <div className="ps-editor-error">
        <Callout
          tone="danger"
          title={
            loaded.error instanceof ApiError && loaded.error.status === 404
              ? 'This pipeline does not exist'
              : 'The pipeline could not be loaded'
          }
          action={
            <>
              <Button onClick={() => void loaded.refetch()} loading={loaded.isFetching}>
                Try again
              </Button>
              <Button variant="ghost" onClick={() => navigate('/pipelines')}>
                Back to pipelines
              </Button>
            </>
          }
        >
          {errorMessage(loaded.error)}
        </Callout>
      </div>
    )
  if (!doc || !pipeline) return <LoadingCanvas label="Loading the editor" toolbar />

  const chosen = selection.steps.size === 1 ? doc.nodes.find((n) => selection.steps.has(n.id)) : undefined
  // What ran is the pipeline as it is saved; a step that is only here has no data yet.
  const deployed = loaded.data ?? pipeline
  const updatePipeline = (patch: Partial<Pipeline>) =>
    change((d) => ({ ...d, pipeline: { ...d.pipeline, ...patch } }), false)
  const addFromLibrary = (type: string) => {
    // The library does not offer these; this also covers a drag from another tab.
    if (disabledTypes.has(type)) return toast.error('Step type disabled', disabledNodeMessage(type))
    graph.add(type, { kind: 'canvas' }, canvas.current?.centre())
  }
  if (library === null) setLibrary(!doc.nodes.length)
  const showLibrary = !readonly && library
  const side = showVersions || Boolean(chosen)

  return (
    <div className="ps-editor">
      <Toolbar
        pipeline={pipeline}
        pipelineId={pipelineId}
        empty={!doc.nodes.length}
        dirty={dirty}
        busy={actions.busy}
        readonlyReason={readonlyReason}
        gitSave={viaGit ? gitSave : undefined}
        canUndo={canUndo}
        canRedo={canRedo}
        onUndo={undo}
        onRedo={redo}
        onArrange={() => {
          graph.arrange()
          requestAnimationFrame(() => canvas.current?.fit())
        }}
        onSchedule={updatePipeline}
        onPreview={() => {
          showRun(null)
          void actions.runPreview()
        }}
        onSave={() => void actions.save()}
        onPublish={() => void actions.publish()}
        onRun={() => void actions.run()}
        onSettings={() => setShowSettings(true)}
        onVersions={() => setShowVersions(true)}
        onCode={() => setShowCode(true)}
        onClone={() => (dirty && !viaGit ? setConfirmClone(true) : void actions.clone())}
        onDownload={() => void actions.download()}
      />

      <ProposedChanges pipelineId={pipelineId} readonly={readonly} />
      {readonly && <div className="ps-readonly">{readonlyReason}</div>}
      {viaGit && <div className="ps-readonly">{gitSave?.hint}</div>}
      {actions.banner && (
        <div className="ps-banner">
          <Callout tone={actions.banner.tone} title={actions.banner.title} onDismiss={actions.dismiss}>
            {actions.banner.body && <span className="ps-banner-body">{actions.banner.body}</span>}
          </Callout>
        </div>
      )}

      <div className={cx('ps-workspace', showLibrary && 'has-library', side && 'has-side')}>
        {showLibrary && <Palette onAdd={addFromLibrary} hidden={hiddenTypes} onClose={() => setLibrary(false)} />}
        <div className="ps-stage">
          <Canvas graph={graph} readonly={readonly} hidden={hiddenTypes} handle={canvas} />
          {!readonly && !showLibrary && (
            <Button
              className="ps-add"
              size="sm"
              icon={<Plus size={15} aria-hidden="true" />}
              onClick={() => setLibrary(true)}
              title="Open the library (A adds a step at the pointer)"
            >
              Add step
            </Button>
          )}
          {!doc.nodes.length && (
            <div className="ps-canvas-empty">
              <strong>{readonly ? 'This pipeline has no steps' : 'Start with where the data comes from'}</strong>
              {!readonly && (
                <span>
                  Pick a source from the library, or drag it here. Then press the plus on its right side to add what
                  comes next.
                </span>
              )}
            </div>
          )}
          {selection.steps.size > 1 && (
            <div className="ps-many" role="toolbar" aria-label="Selected steps">
              <strong>{selection.steps.size} steps selected</strong>
              <Button size="sm" variant="ghost" icon={<Copy size={14} aria-hidden="true" />} onClick={graph.copy}>
                Copy
              </Button>
              {!readonly && (
                <>
                  <Button size="sm" variant="ghost" icon={<CopyPlus size={14} aria-hidden="true" />} onClick={graph.duplicate}>
                    Duplicate
                  </Button>
                  <Button size="sm" variant="ghost" icon={<Trash2 size={14} aria-hidden="true" />} onClick={graph.remove}>
                    Delete
                  </Button>
                </>
              )}
            </div>
          )}
        </div>
        {side && (
          <aside className="ps-side" aria-label={showVersions ? 'Version history' : 'Step'}>
            {showVersions ? (
              <VersionsPanel
                pipelineId={pipelineId}
                dirty={dirty}
                readonly={readonly}
                onClose={() => setShowVersions(false)}
                onRestored={(restored) => {
                  reset(restored)
                  queryClient.setQueryData(pipelineKey(pipelineId), restored)
                  graph.clear()
                  setShowVersions(false)
                }}
              />
            ) : (
              chosen && (
                <NodeInspector
                  key={chosen.id}
                  node={chosen}
                  nodes={doc.nodes}
                  edges={doc.edges}
                  issue={issues.get(chosen.id)}
                  readonly={readonly}
                  onChange={(updated, historyKey) =>
                    change((d) => ({ ...d, nodes: d.nodes.map((n) => (n.id === updated.id ? updated : n)) }), historyKey)
                  }
                  onDelete={graph.remove}
                  onDuplicate={graph.duplicate}
                  onClose={graph.clear}
                  data={
                    runs &&
                    ((side) => (
                      <runs.StepData key={`${side}:${chosen.id}`} pipeline={deployed} runId={shownId} step={chosen.id} side={side} />
                    ))
                  }
                />
              )
            )}
          </aside>
        )}
      </div>

      {runs && shownId && (
        <runs.Panel
          key={shownId}
          pipeline={deployed}
          runId={shownId}
          step={chosen?.id ?? null}
          onStep={(id) => {
            if (!id) return graph.clear()
            graph.select(id)
            requestAnimationFrame(() => canvas.current?.show(id))
          }}
          onClose={() => showRun(null)}
        />
      )}
      {!shownId && actions.preview && <PreviewPanel result={actions.preview} nodes={pipeline.nodes} step={chosen?.id ?? null} onClose={actions.closePreview} />}
      <StatusBar
        nodes={doc.nodes}
        connections={doc.edges.length}
        issues={issues}
        checkState={checkState}
        onCheckAgain={checkAgain}
        readonly={readonly}
        onSelect={(id) => {
          setShowVersions(false)
          graph.select(id)
          requestAnimationFrame(() => canvas.current?.show(id))
        }}
      />

      {showSettings && (
        <SettingsDrawer pipeline={pipeline} readonly={readonly} onChange={updatePipeline} onClose={() => setShowSettings(false)} />
      )}
      {showCode && <CodeViewModal payload={payloadOf(doc)} dirty={dirty} onClose={() => setShowCode(false)} />}
      {graph.ask && <Questions graph={doc} ask={graph.ask} onAnswer={graph.answer} onCancel={graph.cancelAsk} />}
      {confirmClone && (
        <ConfirmDialog
          title="Save before duplicating?"
          confirmLabel="Save and duplicate"
          onCancel={() => setConfirmClone(false)}
          onConfirm={async () => {
            setConfirmClone(false)
            await actions.clone()
          }}
        >
          <p>
            The copy is made from the saved pipeline. Your unsaved changes are saved first so the copy includes them.
          </p>
        </ConfirmDialog>
      )}
      {blocker.state === 'blocked' && (
        <ConfirmDialog
          title="Leave without saving?"
          tone="danger"
          confirmLabel="Discard changes"
          cancelLabel="Stay on this page"
          onCancel={() => blocker.reset()}
          onConfirm={() => blocker.proceed()}
        >
          <p>{pipeline.name} has changes that are not saved. Leaving discards them.</p>
        </ConfirmDialog>
      )}
    </div>
  )
}

/** The pipeline as it would be saved or, when it cannot be saved yet, as it is. */
function payloadOf({ pipeline, nodes, edges }: NonNullable<ReturnType<typeof useDocument>['doc']>): Pipeline {
  try {
    return buildSavePayload(pipeline, nodes, edges)
  } catch {
    return { ...pipeline, nodes, edges }
  }
}

/*
 * The pipeline's open change requests (ADR-046), so whoever edits it knows a
 * proposal is waiting: an edit saved now makes it out of date.
 */
function ProposedChanges({ pipelineId, readonly }: { pipelineId: string; readonly: boolean }) {
  const open = useQuery({
    queryKey: ['pipeline', pipelineId, 'changes', 'open'],
    queryFn: () => pipelineApi.changes(pipelineId, 'open'),
  })
  const list = open.data ?? []
  if (!list.length) return null
  const first = list[0]
  const to = (id: string) => `/pipelines/${encodeURIComponent(pipelineId)}/changes/${encodeURIComponent(id)}`
  return (
    <div className="ps-proposals" role="status">
      <GitPullRequestArrow size={14} aria-hidden="true" />
      <span>
        {list.length === 1 ? (
          <>
            A change is proposed: <Link to={to(first.id)}>{first.title}</Link>.
          </>
        ) : (
          <>
            {list.length} changes are proposed; the newest is <Link to={to(first.id)}>{first.title}</Link>.
          </>
        )}
        {!readonly && ` Saving an edit here makes ${list.length === 1 ? 'it' : 'them'} out of date.`}
      </span>
    </div>
  )
}
