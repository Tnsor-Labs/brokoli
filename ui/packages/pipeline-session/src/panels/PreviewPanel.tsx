import { useState } from 'react'
import { X } from 'lucide-react'
import type { DryRunResponse, PipelineNode } from '@brokoli/api'
import { Badge, Callout, IconButton, RowsTable, StatusBadge, cx } from '@brokoli/ui'

/*
 * Preview output. The server runs the saved pipeline on at most 10 rows per
 * node in a scratch store and returns each node's output, status and error.
 * Nodes that may write outside Brokoli (outputs, notifications, shell, dbt)
 * are held back, as is what follows them, and no run is recorded.
 */
export function PreviewPanel({
  result,
  nodes,
  step,
  onClose,
}: {
  result: DryRunResponse
  nodes: PipelineNode[]
  /** The step that is chosen on the canvas. */
  step: string | null
  onClose: () => void
}) {
  // In the order in which the steps lie on the canvas.
  const at = new Map([...nodes].sort((a, b) => a.position.x - b.position.x || a.position.y - b.position.y).map((n, i) => [n.id, i]))
  const entries = Object.values(result.results ?? {}).sort((a, b) => (at.get(a.node_id) ?? nodes.length) - (at.get(b.node_id) ?? nodes.length))
  const names = new Map(nodes.map((n) => [n.id, n.name]))
  const [chosen, setChosen] = useState<string | null>(null)
  const [followed, setFollowed] = useState(step)
  if (step !== followed) {
    setFollowed(step)
    setChosen(step)
  }
  const current =
    entries.find((r) => r.node_id === (chosen ?? step)) ?? entries.find((r) => r.error) ?? entries.findLast((r) => r.rows?.length) ?? entries[0]
  const active = current?.node_id
  const columns = current?.columns ?? []
  return (
    <section className="ps-preview" aria-label="Preview results">
      <header className="ps-preview-head">
        <div>
          <h3>Preview</h3>
          <p>
            The saved pipeline, run on up to 10 rows per step. Nothing is written: steps that act outside Brokoli are held back, and no run is recorded.
          </p>
        </div>
        <IconButton label="Close preview" onClick={onClose}>
          <X size={16} aria-hidden="true" />
        </IconButton>
      </header>
      {result.error && (
        <Callout tone="danger" title="The preview stopped early">
          {result.error}
        </Callout>
      )}
      {!entries.length ? (
        <p className="ps-form-note">No step made rows.</p>
      ) : (
        <div className="ps-preview-body">
          <div className="ps-preview-tabs" role="tablist" aria-label="Step">
            {entries.map((r) => (
              <button key={r.node_id} type="button" role="tab" aria-selected={r.node_id === active} className={cx(r.node_id === active && 'is-active')} onClick={() => setChosen(r.node_id)}>
                <span>{names.get(r.node_id) || r.name || r.node_id}</span>
                {r.status === 'held' || r.status === 'not_run' ? (
                  <Badge tone="neutral">{r.status === 'held' ? 'held' : 'not run'}</Badge>
                ) : (
                  <StatusBadge status={r.error ? 'failed' : r.status} />
                )}
                <small className="bk-mono">{r.rows?.length ?? 0}</small>
              </button>
            ))}
          </div>
          <div className="ps-preview-content">
            {current?.error && <Callout tone="danger">{current.error}</Callout>}
            {current?.status === 'skipped' && <p className="ps-form-note">Skipped: this step is on a branch that did not match.</p>}
            {(current?.status === 'held' || current?.status === 'not_run') && (
              <p className="ps-form-note">{current.reason}.</p>
            )}
            {columns.length > 0 ? (
              <RowsTable columns={columns} rows={current?.rows ?? []} />
            ) : (
              !current?.error &&
              current?.status !== 'skipped' &&
              current?.status !== 'held' &&
              current?.status !== 'not_run' && <p className="ps-form-note">This step made no columns.</p>
            )}
          </div>
        </div>
      )}
    </section>
  )
}
