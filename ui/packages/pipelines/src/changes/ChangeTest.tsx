import { useMemo, useState } from 'react'
import { useMutation } from '@tanstack/react-query'
import { FlaskConical } from 'lucide-react'
import { pipelineApi, type ChangeRequest, type PipelinePreview } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import { Badge, Button, Callout, ConfirmDialog, EmptyState, Skeleton, StatusBadge, cx, errorMessage, shorten } from '@brokoli/ui'
import { compareTest, graphDiff, type NodeComparison } from './review'

/** A change request tried on a few rows, next to the pipeline as it is. */
export function TestTab({ cr, pipelineId }: { cr: ChangeRequest; pipelineId: string }) {
  const session = useSession()
  const [warned, setWarned] = useState(false)
  const marks = useMemo(() => graphDiff(undefined, cr.proposed, cr.diff).marks, [cr])
  const test = useMutation({ mutationFn: () => pipelineApi.testChange(pipelineId, cr.id, 10) })
  const canRun = session.can('pipelines.run')
  const blocked = !canRun
    ? 'Testing a change needs permission to run this pipeline.'
    : !cr.validation.valid
      ? 'The proposed pipeline is not valid, so it cannot be tested.'
      : null
  const rows = test.data ? compareTest(test.data, marks) : []
  return (
    <div className="bk-cr-test">
      <Callout
        tone="info"
        title="Test the change on a few rows"
        action={
          <Button
            variant="primary"
            icon={<FlaskConical size={15} aria-hidden="true" />}
            loading={test.isPending}
            disabled={Boolean(blocked)}
            title={blocked ?? 'Preview the current and proposed pipelines'}
            onClick={() => (warned ? test.mutate() : setWarned(true))}
          >
            {test.data ? 'Test again' : 'Run test'}
          </Button>
        }
      >
        Runs the current pipeline and the proposed one side by side and keeps the first 10 rows of
        each step. Nothing is written: sinks, notifications and other steps that act outside Brokoli
        are held back, and no run is recorded. Sources are read in full, so a large source takes as
        long as it takes to read.
      </Callout>
      {warned && !test.isPending && !test.data && (
        <ConfirmDialog
          title="Run the proposed code?"
          confirmLabel="Run test"
          onCancel={() => setWarned(false)}
          onConfirm={() => {
            test.mutate()
          }}
        >
          The test runs this change&apos;s code steps as they are proposed, with the pipeline&apos;s
          connections and secrets, in the same sandbox as a run.{' '}
          {cr.created_by_kind === 'agent' &&
            'An agent wrote this change: read its code in the Changes tab first.'}
        </ConfirmDialog>
      )}
      {test.isError && (
        <Callout tone="danger" title="The test could not run">
          {errorMessage(test.error)}
        </Callout>
      )}
      {test.isPending && <Skeleton height={200} />}
      {test.data && (
        <>
          <TopErrors label="current" pv={test.data.current} />
          <TopErrors label="proposed" pv={test.data.proposed} />
          {rows.length === 0 ? (
            <EmptyState title="Nothing to compare">The pipeline has no steps.</EmptyState>
          ) : (
            <div className="bk-cr-compare">
              {rows.map((r) => (
                <Comparison key={r.id} row={r} />
              ))}
            </div>
          )}
        </>
      )}
    </div>
  )
}

function TopErrors({ label, pv }: { label: string; pv: PipelinePreview }) {
  if (!pv.error) return null
  return (
    <Callout
      tone={label === 'proposed' ? 'danger' : 'warning'}
      title={`The ${label} pipeline stopped`}
    >
      {pv.error}
    </Callout>
  )
}

function Comparison({ row }: { row: NodeComparison }) {
  const [open, setOpen] = useState(Boolean(row.verdict) && row.after?.status !== 'held')
  const held = row.after?.status === 'held' || row.after?.status === 'not_run'
  return (
    <section
      className={cx('bk-cr-cmp', row.mark && `is-${row.mark}`, row.verdict && 'has-verdict')}
    >
      <button
        type="button"
        className="bk-cr-cmp-head"
        onClick={() => setOpen((v) => !v)}
        aria-expanded={open}
      >
        <strong>{row.name}</strong>
        <small className="bk-mono">{row.type}</small>
        {row.mark && (
          <Badge
            tone={row.mark === 'added' ? 'success' : row.mark === 'removed' ? 'danger' : 'warning'}
          >
            {row.mark}
          </Badge>
        )}
        <span className="bk-cr-cmp-status">
          <Status s={row.before} /> <span aria-hidden="true">→</span> <Status s={row.after} />
        </span>
        <span className="bk-cr-cmp-verdict">
          {row.verdict ||
            (held
              ? row.after?.reason
              : row.failsInBoth
                ? 'Fails in both versions'
                : 'No difference')}
        </span>
      </button>
      {open && (
        <div className="bk-cr-cmp-body">
          <Sample
            title="Current"
            node={row.before}
            highlight={row.columnsDropped}
            cells={row.changedCells}
          />
          <Sample
            title="Proposed"
            node={row.after}
            highlight={row.columnsAdded}
            cells={row.changedCells}
          />
        </div>
      )}
    </section>
  )
}

function Status({ s }: { s?: PipelinePreview['nodes'][number] }) {
  if (!s) return <Badge tone="neutral">absent</Badge>
  if (s.status === 'held') return <Badge tone="neutral">held</Badge>
  if (s.status === 'not_run') return <Badge tone="neutral">not run</Badge>
  return <StatusBadge status={s.status} />
}

function Sample({
  title,
  node,
  highlight,
  cells,
}: {
  title: string
  node?: PipelinePreview['nodes'][number]
  /** Columns only this side has. */
  highlight: string[]
  /** "row:column" of the values that differ between the two sides. */
  cells: Set<string>
}) {
  const cols = node?.columns ?? []
  const rows = node?.rows ?? []
  return (
    <div className="bk-cr-sample">
      <span className="bk-cr-sample-title">{title}</span>
      {!node ? (
        <p className="bk-muted">Not in this version.</p>
      ) : node.error ? (
        <pre className="bk-cr-error">{node.error}</pre>
      ) : node.status === 'held' || node.status === 'not_run' ? (
        <p className="bk-muted">{node.reason}</p>
      ) : !cols.length ? (
        <p className="bk-muted">No rows.</p>
      ) : (
        <div className="bk-cr-table">
          <table>
            <thead>
              <tr>
                {cols.map((c) => (
                  <th key={c} className={highlight.includes(c) ? 'is-highlight' : undefined}>
                    {c}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {rows.map((r, i) => (
                <tr key={i}>
                  {cols.map((c) => (
                    <td
                      key={c}
                      className={cx(
                        highlight.includes(c) && 'is-highlight',
                        cells.has(`${i}:${c}`) && 'is-changed',
                      )}
                    >
                      {cell(r[c])}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  )
}

function cell(v: unknown): string {
  if (v === null || v === undefined) return ''
  const s = typeof v === 'string' ? v : JSON.stringify(v)
  return shorten(s, 120)
}
