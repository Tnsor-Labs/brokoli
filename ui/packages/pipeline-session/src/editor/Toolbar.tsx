import { Link, useNavigate } from 'react-router-dom'
import { Code2, Copy, Download, Eye, History, LayoutGrid, Lock, Play, Redo2, Rocket, Settings2, Undo2, Workflow } from 'lucide-react'
import type { Pipeline } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import { Button, IconButton, Menu, cx, formatRelative } from '@brokoli/ui'
import { SchedulePopover } from '../panels/SchedulePopover'
import type { GitSave } from './EditorPage'
import type { Busy } from './usePipelineActions'

export function Toolbar({
  pipeline,
  pipelineId,
  empty,
  dirty,
  busy,
  readonlyReason,
  gitSave,
  canUndo,
  canRedo,
  onUndo,
  onRedo,
  onArrange,
  onSchedule,
  onPreview,
  onSave,
  onPublish,
  onRun,
  onSettings,
  onVersions,
  onCode,
  onClone,
  onDownload,
}: {
  pipeline: Pipeline
  pipelineId: string
  empty: boolean
  dirty: boolean
  busy: Busy
  readonlyReason: string
  /** Set when saving proposes the edit to the pipeline's repository. */
  gitSave?: GitSave
  canUndo: boolean
  canRedo: boolean
  onUndo: () => void
  onRedo: () => void
  onArrange: () => void
  onSchedule: (patch: Partial<Pipeline>) => void
  onPreview: () => void
  onSave: () => void
  onPublish: () => void
  onRun: () => void
  onSettings: () => void
  onVersions: () => void
  onCode: () => void
  onClone: () => void
  onDownload: () => void
}) {
  const session = useSession()
  const navigate = useNavigate()
  const readonly = Boolean(readonlyReason)
  const runs = `/pipelines/${encodeURIComponent(pipelineId)}/runs`
  const state =
    busy === 'save'
      ? 'Saving'
      : dirty
        ? 'Unsaved changes'
        : pipeline.updated_at
          ? `Saved ${formatRelative(pipeline.updated_at)}`
          : 'Saved'
  return (
    <header className="ps-toolbar">
      <div className="ps-toolbar-left">
        <nav className="ps-crumbs" aria-label="Breadcrumb">
          <Link to="/pipelines">Pipelines</Link>
          <span aria-hidden="true">/</span>
          <h1 className="ps-crumb-name">
            <Link to={runs} title={pipeline.name}>
              {pipeline.name}
            </Link>
          </h1>
        </nav>
        {pipeline.draft && <span className="ps-pill is-draft">Draft</span>}
        {readonly && (
          <span className="ps-pill" title={readonlyReason}>
            <Lock size={12} aria-hidden="true" /> Read only
          </span>
        )}
        {gitSave && (
          <span className="ps-pill" title={gitSave.hint}>
            Git
          </span>
        )}
        <span className={cx('ps-save-state', dirty && 'is-dirty')} role="status">
          <i aria-hidden="true" />
          {state}
        </span>
      </div>
      <div className="ps-toolbar-right">
        {!readonly && (
          <>
            <IconButton label="Undo (Ctrl+Z)" onClick={onUndo} disabled={!canUndo}>
              <Undo2 size={16} aria-hidden="true" />
            </IconButton>
            <IconButton label="Redo (Ctrl+Shift+Z)" onClick={onRedo} disabled={!canRedo}>
              <Redo2 size={16} aria-hidden="true" />
            </IconButton>
            <IconButton label="Arrange all steps" onClick={onArrange} disabled={empty}>
              <LayoutGrid size={16} aria-hidden="true" />
            </IconButton>
            <span className="ps-divider" aria-hidden="true" />
          </>
        )}
        <SchedulePopover pipeline={pipeline} readonly={readonly} onChange={onSchedule} />
        <Menu
          label="More actions"
          items={[
            { id: 'runs', label: 'View runs', icon: <Workflow size={15} />, onSelect: () => navigate(runs) },
            { id: 'settings', label: 'Pipeline settings', icon: <Settings2 size={15} />, onSelect: onSettings },
            { id: 'versions', label: 'Version history', icon: <History size={15} />, onSelect: onVersions },
            { id: 'code', label: 'View as YAML or JSON', icon: <Code2 size={15} />, onSelect: onCode },
            'separator',
            ...(session.can('pipelines.edit')
              ? [{ id: 'clone', label: 'Duplicate pipeline', icon: <Copy size={15} />, onSelect: onClone }]
              : []),
            ...(session.can('pipelines.export')
              ? [{ id: 'export', label: 'Download saved YAML', icon: <Download size={15} />, onSelect: onDownload }]
              : []),
          ]}
        />
        <span className="ps-divider" aria-hidden="true" />
        <Button
          size="sm"
          variant="ghost"
          icon={<Eye size={15} aria-hidden="true" />}
          onClick={onPreview}
          loading={busy === 'preview'}
          disabled={!session.can('pipelines.run') || empty}
          title="Run the saved pipeline on up to 10 rows per step, and write nothing"
        >
          Preview
        </Button>
        {!readonly && (
          <Button
            size="sm"
            variant={dirty && !pipeline.draft ? 'primary' : 'secondary'}
            onClick={onSave}
            loading={busy === 'save'}
            disabled={Boolean(gitSave) && !dirty}
            title={`${gitSave?.label ?? 'Save'} (Ctrl+S)`}
          >
            {gitSave?.label ?? 'Save'}
          </Button>
        )}
        {pipeline.draft
          ? !readonly && (
              <Button
                size="sm"
                variant="primary"
                icon={<Rocket size={14} aria-hidden="true" />}
                onClick={onPublish}
                loading={busy === 'publish'}
                title="Validate the pipeline fully and make it runnable"
              >
                Publish
              </Button>
            )
          : session.can('pipelines.run') && (
              <Button
                size="sm"
                variant="primary"
                icon={<Play size={14} aria-hidden="true" />}
                onClick={onRun}
                loading={busy === 'run'}
                title={dirty ? 'Save and run' : 'Run now'}
              >
                Run
              </Button>
            )}
      </div>
    </header>
  )
}
