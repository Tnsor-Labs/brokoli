import { useMemo, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate } from 'react-router-dom'
import { Bot, GitPullRequestArrow, User } from 'lucide-react'
import { pipelineApi, type ChangeRequest, type Pipeline } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import { PipelineGraph } from '@brokoli/pipeline-session'
import { Badge, Button, ConfirmDialog, LoadError, LoadingLines, Page, PageHeader, Skeleton, Tabs, Textarea, formatRelative, useToast } from '@brokoli/ui'
import { keys, paths } from '../keys'
import { cannotApply, changeAuthor } from '../runs/changes'
import { diffCounts, graphDiff } from './review'
import { Changes } from './ChangeDiff'
import { Overview } from './ChangeOverview'
import { TestTab } from './ChangeTest'
import './changes.css'

/*
 * One change request, reviewed (ADR-046): what it says, what it changes
 * node by node, the graph it makes, and a test of it on a few rows, before
 * a person applies or declines it.
 */

type Tab = 'overview' | 'changes' | 'graph' | 'test'

export function ChangeReviewPage({
  pipelineId,
  changeId,
}: {
  pipelineId: string
  changeId: string
}) {
  const pipeline = useQuery({
    queryKey: keys.pipeline(pipelineId),
    queryFn: () => pipelineApi.get(pipelineId),
  })
  const change = useQuery({
    queryKey: [...keys.pipeline(pipelineId), 'changes', changeId],
    queryFn: () => pipelineApi.change(pipelineId, changeId),
  })
  const [tab, setTab] = useState<Tab>('overview')
  const p = pipeline.data
  const cr = change.data
  const failed = [change, pipeline].find((q) => q.isError && !q.data)
  const counts = diffCounts(cr?.diff)
  const changedCount =
    counts.added + counts.changed + counts.removed + counts.settings + (counts.edges ? 1 : 0)

  return (
    <Page wide className="bk-cr-page">
      <nav className="bk-crumbs" aria-label="Breadcrumb">
        <Link to={paths.list}>Pipelines</Link>
        <span aria-hidden="true">/</span>
        <Link to={paths.runs(pipelineId)}>{p?.name ?? 'Pipeline'}</Link>
        <span aria-hidden="true">/</span>
        <span aria-current="page">Proposed change</span>
      </nav>
      <PageHeader
        title={cr?.title ?? (failed ? 'Proposed change' : <Skeleton width={360} height={32} />)}
        meta={cr && <ChangeMeta cr={cr} />}
        actions={cr && p && <Decision cr={cr} pipeline={p} />}
      />
      <Tabs<Tab>
        label="Review"
        value={tab}
        onChange={setTab}
        items={[
          { id: 'overview', label: 'Overview' },
          { id: 'changes', label: 'Changes', count: changedCount || undefined },
          { id: 'graph', label: 'Graph' },
          { id: 'test', label: 'Test' },
        ]}
      />
      {failed ? (
        <LoadError what={failed === change ? 'This change request' : 'The pipeline'} error={failed.error} onRetry={failed.refetch} />
      ) : !cr || !p ? (
        <LoadingLines label="Loading the change" rows={8} />
      ) : tab === 'overview' ? (
        <Overview cr={cr} />
      ) : tab === 'changes' ? (
        <Changes cr={cr} current={p} />
      ) : tab === 'graph' ? (
        <GraphTab cr={cr} current={p} />
      ) : (
        <TestTab cr={cr} pipelineId={pipelineId} />
      )}
    </Page>
  )
}

function ChangeMeta({ cr }: { cr: ChangeRequest }) {
  const Icon = cr.created_by_kind === 'agent' ? Bot : User
  return (
    <>
      <span className="bk-cr-author">
        <Icon size={14} aria-hidden="true" /> {changeAuthor(cr)} · {formatRelative(cr.created_at)}
      </span>
      {cr.status !== 'open' && (
        <Badge tone={cr.status === 'applied' ? 'success' : 'neutral'}>{cr.status}</Badge>
      )}
      {cr.stale && <Badge tone="warning">Out of date</Badge>}
      {cr.validation.valid ? (
        <Badge tone="success">Valid</Badge>
      ) : (
        <Badge tone="danger">Not valid</Badge>
      )}
      {cr.delivery?.url && (
        <a className="bk-cr-delivery" href={cr.delivery.url} target="_blank" rel="noreferrer">
          <GitPullRequestArrow size={13} aria-hidden="true" /> Pull request
        </a>
      )}
    </>
  )
}

// ── Apply / Decline ──

function Decision({ cr, pipeline }: { cr: ChangeRequest; pipeline: Pipeline }) {
  const session = useSession()
  const toast = useToast()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [confirm, setConfirm] = useState<null | 'apply' | 'decline'>(null)
  const [reason, setReason] = useState('')
  if (cr.status !== 'open') return null
  const blocked = cannotApply(cr, {
    canEdit: session.can('pipelines.edit'),
    fromGit: pipeline.source === 'git',
  })
  const mine = session.user?.id === cr.created_by
  const mayDecline = session.can('pipelines.edit') || mine
  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: keys.pipeline(cr.pipeline_id) })
    void queryClient.invalidateQueries({ queryKey: keys.summary })
  }
  return (
    <>
      {mayDecline && (
        <Button onClick={() => setConfirm('decline')}>{mine ? 'Withdraw' : 'Decline'}</Button>
      )}
      <Button
        variant="primary"
        disabled={Boolean(blocked)}
        title={blocked ?? 'Apply this change'}
        onClick={() => setConfirm('apply')}
      >
        Apply
      </Button>
      {confirm === 'apply' && (
        <ConfirmDialog
          title={`Apply "${cr.title}"?`}
          confirmLabel="Apply"
          onCancel={() => setConfirm(null)}
          onConfirm={async () => {
            try {
              const res = await pipelineApi.applyChange(cr.pipeline_id, cr.id)
              toast.success('Change applied', `The pipeline is now version ${res.version}.`)
              refresh()
              navigate(paths.runs(cr.pipeline_id))
            } catch (e) {
              toast.error('Not applied', e)
            }
            setConfirm(null)
          }}
        >
          The pipeline becomes the proposed version, as if it were saved from the editor. The
          previous version stays in its history.
        </ConfirmDialog>
      )}
      {confirm === 'decline' && (
        <ConfirmDialog
          title={`${mine ? 'Withdraw' : 'Decline'} "${cr.title}"?`}
          confirmLabel={mine ? 'Withdraw' : 'Decline'}
          tone="danger"
          onCancel={() => setConfirm(null)}
          onConfirm={async () => {
            try {
              await pipelineApi.declineChange(cr.pipeline_id, cr.id, reason)
              toast.success(mine ? 'Change withdrawn' : 'Change declined')
              refresh()
              navigate(paths.runs(cr.pipeline_id))
            } catch (e) {
              toast.error('Not declined', e)
            }
            setConfirm(null)
          }}
        >
          <Textarea
            aria-label="Reason (optional)"
            placeholder="Why, for whoever proposed it (optional)"
            value={reason}
            onChange={(e) => setReason(e.target.value)}
          />
        </ConfirmDialog>
      )}
    </>
  )
}

function GraphTab({ cr, current }: { cr: ChangeRequest; current: Pipeline }) {
  const g = useMemo(() => graphDiff(current, cr.proposed, cr.diff), [current, cr])
  return (
    <div className="bk-cr-graph">
      <div className="bk-cr-legend" aria-label="Legend">
        <span className="is-added">Added</span>
        <span className="is-changed">Changed</span>
        <span className="is-removed">Removed</span>
      </div>
      <div className="bk-cr-graph-canvas">
        <PipelineGraph nodes={g.nodes} edges={g.edges} marks={g.marks} edgeMarks={g.edgeMarks} />
      </div>
    </div>
  )
}
