import { useMemo, useState } from 'react'
import { Minus, Plus } from 'lucide-react'
import { type ChangeRequest, type FieldChange, type Pipeline, type PipelineNode } from '@brokoli/api'
import { Badge, Skeleton, cx } from '@brokoli/ui'
import { codeLanguage, fieldKind, fieldLabel, hunks, lineDiff, showValue, type Mark } from './review'

/** What a change request changes, step by step. */
export function Changes({ cr, current }: { cr: ChangeRequest; current: Pipeline }) {
  const diff = cr.diff
  const proposed = cr.proposed
  const names = useMemo(() => {
    const m = new Map<string, string>()
    for (const n of [...(current.nodes ?? []), ...(proposed?.nodes ?? [])])
      m.set(n.id, n.name || n.id)
    return m
  }, [current, proposed])
  const nodeOf = (list: PipelineNode[] | undefined, id: string) => list?.find((n) => n.id === id)
  if (!diff) return <Skeleton height={200} />
  const edges = [
    ...(diff.edges_removed ?? []).map((e) => ({ e, mark: 'removed' as const })),
    ...(diff.edges_added ?? []).map((e) => ({ e, mark: 'added' as const })),
  ]
  return (
    <div className="bk-cr-changes">
      {(diff.pipeline ?? []).length > 0 && (
        <NodeSection title="Pipeline settings" mark="changed">
          {(diff.pipeline ?? []).map((c) => (
            <FieldDiff key={c.field} change={c} nodeType="" />
          ))}
        </NodeSection>
      )}
      {(diff.nodes_changed ?? []).map((n) => (
        <NodeSection key={n.id} title={n.name} type={n.type} mark="changed">
          {n.changes.map((c) => (
            <FieldDiff
              key={c.field}
              change={c}
              nodeType={n.type}
              node={nodeOf(proposed?.nodes, n.id)}
            />
          ))}
        </NodeSection>
      ))}
      {(diff.nodes_added ?? []).map((n) => {
        const node = nodeOf(proposed?.nodes, n.id)
        return (
          <NodeSection key={n.id} title={n.name} type={n.type} mark="added">
            {Object.entries(node?.config ?? {})
              .filter(([k]) => !k.startsWith('_'))
              .map(([k, v]) => (
                <FieldDiff
                  key={k}
                  change={{ field: `config.${k}`, after: v }}
                  nodeType={n.type}
                  node={node}
                />
              ))}
          </NodeSection>
        )
      })}
      {(diff.nodes_removed ?? []).map((n) => (
        <NodeSection key={n.id} title={n.name} type={n.type} mark="removed">
          <p className="bk-muted">This node and its settings are removed.</p>
        </NodeSection>
      ))}
      {edges.length > 0 && (
        <NodeSection title="Connections" mark="changed">
          <ul className="bk-cr-edges">
            {edges.map(({ e, mark }) => (
              <li key={`${mark}${e.from}${e.to}`} className={`is-${mark}`}>
                {mark === 'added' ? (
                  <Plus size={13} aria-label="Connects" />
                ) : (
                  <Minus size={13} aria-label="Disconnects" />
                )}
                <span>{names.get(e.from) ?? e.from}</span>
                <span aria-hidden="true">→</span>
                <span>{names.get(e.to) ?? e.to}</span>
                {e.condition !== undefined && (
                  <Badge tone="neutral">when {String(e.condition)}</Badge>
                )}
              </li>
            ))}
          </ul>
        </NodeSection>
      )}
    </div>
  )
}

function NodeSection({
  title,
  type,
  mark,
  children,
}: {
  title: string
  type?: string
  mark: Mark
  children: React.ReactNode
}) {
  const label = { added: 'Added', changed: 'Changed', removed: 'Removed' }[mark]
  return (
    <section className={cx('bk-cr-node', `is-${mark}`)}>
      <header>
        <Badge tone={mark === 'added' ? 'success' : mark === 'removed' ? 'danger' : 'warning'}>
          {label}
        </Badge>
        <strong>{title}</strong>
        {type && <small className="bk-mono">{type}</small>}
      </header>
      <div className="bk-cr-node-body">{children}</div>
    </section>
  )
}

function FieldDiff({
  change,
  nodeType,
  node,
}: {
  change: FieldChange
  nodeType: string
  node?: PipelineNode
}) {
  const label = fieldLabel(change.field)
  if (fieldKind(change) === 'text') {
    return (
      <div className="bk-cr-field">
        <div className="bk-cr-field-label">
          {label} <small>{codeLanguage(nodeType, change.field, node)}</small>
        </div>
        <CodeDiff before={showValue(change.before)} after={showValue(change.after)} />
      </div>
    )
  }
  const before = showValue(change.before)
  const after = showValue(change.after)
  return (
    <div className="bk-cr-field">
      <div className="bk-cr-field-label">{label}</div>
      <div className="bk-cr-values">
        <div className="is-before">
          <span>Before</span>
          <pre>{before || <em>not set</em>}</pre>
        </div>
        <div className="is-after">
          <span>After</span>
          <pre>{after || <em>not set</em>}</pre>
        </div>
      </div>
    </div>
  )
}

function CodeDiff({ before, after }: { before: string; after: string }) {
  const [all, setAll] = useState(false)
  const lines = useMemo(() => lineDiff(before, after), [before, after])
  const cut = useMemo(() => hunks(lines, 3), [lines])
  const shown = all ? [{ lines, hiddenBefore: 0 }] : cut.hunks
  const hidden = cut.hunks.reduce((n, h) => n + h.hiddenBefore, 0) + cut.hiddenAfter
  return (
    <div className="bk-cr-code">
      <table>
        <tbody>
          {shown.map((h, hi) => (
            <HunkRows key={hi} hunk={h} onExpand={() => setAll(true)} />
          ))}
          {!all && cut.hiddenAfter > 0 && (
            <Gap count={cut.hiddenAfter} onExpand={() => setAll(true)} />
          )}
        </tbody>
      </table>
      {!all && hidden > 0 && (
        <button type="button" className="bk-cr-code-all" onClick={() => setAll(true)}>
          Show the whole file
        </button>
      )}
    </div>
  )
}

function HunkRows({
  hunk,
  onExpand,
}: {
  hunk: { lines: ReturnType<typeof lineDiff>; hiddenBefore: number }
  onExpand: () => void
}) {
  return (
    <>
      {hunk.hiddenBefore > 0 && <Gap count={hunk.hiddenBefore} onExpand={onExpand} />}
      {hunk.lines.map((l, i) => (
        <tr key={i} className={`is-${l.kind}`}>
          <td className="bk-cr-ln">{l.before ?? ''}</td>
          <td className="bk-cr-ln">{l.after ?? ''}</td>
          <td className="bk-cr-sign" aria-hidden="true">
            {l.kind === 'add' ? '+' : l.kind === 'del' ? '-' : ''}
          </td>
          <td className="bk-cr-text">
            <span className="bk-sr-only">
              {l.kind === 'add' ? 'added: ' : l.kind === 'del' ? 'removed: ' : ''}
            </span>
            {l.text || ' '}
          </td>
        </tr>
      ))}
    </>
  )
}

function Gap({ count, onExpand }: { count: number; onExpand: () => void }) {
  return (
    <tr className="is-gap">
      <td colSpan={4}>
        <button type="button" onClick={onExpand}>
          {count} unchanged line{count === 1 ? '' : 's'}
        </button>
      </td>
    </tr>
  )
}
