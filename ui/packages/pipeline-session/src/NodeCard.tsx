import { Handle, Position, type Node, type NodeProps } from '@xyflow/react'
import { AlertTriangle } from 'lucide-react'
import type { PipelineNode } from '@brokoli/api'
import { cx, statusMeta } from '@brokoli/ui'
import { FAMILY_COLOR, catalogEntry, portsFor } from './catalog'

export type NodeCardData = {
  node: PipelineNode
  /** Runtime status (read-only graphs on the runs page). */
  status?: string
  /** Validation result from the server, or structural warnings from the editor. */
  issue?: { level: 'error' | 'warning'; messages: string[] }
  readonly?: boolean
  /** The server refuses this node type (BROKOLI_DISABLED_NODE_TYPES): it cannot run here. */
  disabled?: boolean
  /** What a change request does to this node (its review graph). */
  mark?: 'added' | 'changed' | 'removed'
}

export type FlowNode = Node<NodeCardData, 'brokoli' | 'brokoliGroup'>

export function NodeCard({ data, selected }: NodeProps<FlowNode>) {
  const { node, status, issue, disabled, mark } = data
  const entry = catalogEntry(node.type)
  const ports = portsFor(node)
  const meta = status ? statusMeta(status) : null
  const kind =
    node.type === 'migrate'
      ? `${entry.label.toLowerCase()} · standalone`
      : node.type === 'group'
        ? groupSummary(node)
        : entry.label.toLowerCase()
  return (
    <div
      className={cx(
        'ps-node',
        selected && 'is-selected',
        issue && `has-${issue.level}`,
        meta && `bk-tone-${meta.tone}`,
        meta && 'has-status',
        disabled && 'is-disabled-type',
        mark && `is-diff-${mark}`,
      )}
      style={{ ['--family' as string]: FAMILY_COLOR[entry.family] }}
      title={issue ? issue.messages.join('\n') : undefined}
    >
      {ports.input && <Handle type="target" position={Position.Left} className="ps-handle" />}
      <span className="ps-node-badge" aria-hidden="true">
        <entry.glyph size={19} strokeWidth={1.75} />
      </span>
      <span className="ps-node-text">
        <strong>{node.name || entry.label}</strong>
        <small>{disabled ? `${kind} · disabled` : mark ? `${kind} · ${mark}` : kind}</small>
      </span>
      {meta && (
        <span className={cx('ps-node-status', meta.pulse && 'is-live')} title={meta.label} aria-label={meta.label}>
          <i />
        </span>
      )}
      {issue && (
        <span className="ps-node-issue" aria-label={issue.messages.join('. ')}>
          <AlertTriangle size={12} aria-hidden="true" />
        </span>
      )}
      {ports.output && <Handle type="source" position={Position.Right} className="ps-handle" />}
    </div>
  )
}

/** A group's one-line summary: how it combines, and how many inner steps. */
function groupSummary(node: PipelineNode): string {
  const collect = node.collect ?? 'union'
  const steps = node.nodes?.length ?? 0
  return `mapped · ${collect} · ${steps} ${steps === 1 ? 'step' : 'steps'}`
}

/**
 * The container for a mapped group (ADR-050 phase 2): a framed region whose
 * header names the group and its collect mode, and whose body holds the
 * inner subgraph. React Flow renders the inner nodes as this node's children
 * (parentId), positioned below the header; this component draws only the
 * frame and header, and the input/output handles that carry the group's one
 * incoming and one outgoing edge.
 */
export function GroupContainer({ data, selected }: NodeProps<FlowNode>) {
  const { node, status, mark, disabled } = data
  const entry = catalogEntry('group')
  const collect = node.collect ?? 'union'
  const meta = status ? statusMeta(status) : null
  return (
    <div
      className={cx(
        'ps-group',
        selected && 'is-selected',
        meta && `bk-tone-${meta.tone}`,
        meta && 'has-status',
        disabled && 'is-disabled-type',
        mark && `is-diff-${mark}`,
      )}
      style={{ ['--family' as string]: FAMILY_COLOR[entry.family] }}
    >
      <Handle type="target" position={Position.Left} className="ps-handle" />
      <div className="ps-group-head">
        <span className="ps-group-badge" aria-hidden="true">
          <entry.glyph size={16} strokeWidth={1.75} />
        </span>
        <span className="ps-group-text">
          <strong>{node.name || entry.label}</strong>
          <small>maps each item · collect {collect}</small>
        </span>
        {meta && (
          <span className={cx('ps-node-status', meta.pulse && 'is-live')} title={meta.label} aria-label={meta.label}>
            <i />
          </span>
        )}
      </div>
      <Handle type="source" position={Position.Right} className="ps-handle" />
    </div>
  )
}

export const nodeTypes = { brokoli: NodeCard, brokoliGroup: GroupContainer }
