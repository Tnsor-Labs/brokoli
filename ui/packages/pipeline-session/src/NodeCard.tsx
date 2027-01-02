import { Handle, Position, useConnection, type Node, type NodeProps } from '@xyflow/react'
import { AlertTriangle, Plus } from 'lucide-react'
import type { PipelineNode } from '@brokoli/api'
import { cx, statusMeta } from '@brokoli/ui'
import { FAMILY_COLOR, catalogEntry, portsFor } from './catalog'
import { useCanvasActions } from './editor/canvasActions'
import type { Issue } from './editor/useChecks'
import { stepLine } from './summary'

export type NodeCardData = {
  node: PipelineNode
  /** Runtime status (read-only graphs on the runs page). */
  status?: string
  /** What is wrong with it, in the editor. */
  issue?: Issue
  readonly?: boolean
  /** What it did in a run, in place of what it is set to do. */
  did?: string
  /** Something comes after it. */
  hasNext?: boolean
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
  const actions = useCanvasActions()
  // A connection that is being drawn may be let go anywhere on a step that can take it.
  const from = useConnection((c) => (c.inProgress ? c.fromNode.id : null))
  const end = useConnection((c) => (c.inProgress ? (c.fromHandle.type === 'source' ? 'target' : 'source') : null))
  const other = actions && from !== null && from !== node.id
  const problem = other ? (end === 'target' ? actions.problem(from, node.id) : actions.problem(node.id, from)) : null
  const open = other && !problem ? end : null
  const todo = issue?.level === 'todo'
  const does = data.did ? data.did : todo ? 'Not set up yet' : node.type === 'group' ? groupSummary(node) : stepLine(node)
  const wrong = [...(issue?.errors ?? []), ...(issue?.warnings ?? [])]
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
        data.hasNext && 'has-next',
        open && 'is-open',
        problem && 'is-closed',
      )}
      style={{ ['--family' as string]: FAMILY_COLOR[entry.family] }}
      title={problem ?? (wrong.length ? wrong.join('\n') : `${entry.label}: ${node.name}`)}
    >
      {ports.input && <Handle type="target" position={Position.Left} className={cx('ps-handle', open === 'target' && 'is-whole')} />}
      <span className="ps-node-badge" aria-hidden="true">
        <entry.glyph size={18} strokeWidth={1.75} />
      </span>
      <span className="ps-node-text">
        <strong>{node.name || entry.label}</strong>
        <small>{disabled ? `${entry.label}: disabled here` : does}</small>
      </span>
      {meta && (
        <span className={cx('ps-node-status', meta.pulse && 'is-live')} role="img" title={meta.label} aria-label={meta.label}>
          <i />
        </span>
      )}
      {issue && !todo && (
        <span className="ps-node-issue" role="img" aria-label={wrong.join('. ')}>
          <AlertTriangle size={12} aria-hidden="true" />
        </span>
      )}
      {ports.output && <Handle type="source" position={Position.Right} className={cx('ps-handle', open === 'source' && 'is-whole')} />}
      {actions && ports.output && (
        <button
          type="button"
          className="ps-node-add nodrag nopan"
          aria-label={`Add a step after ${node.name}`}
          title="Add the next step"
          onClick={(e) => {
            e.stopPropagation()
            actions.add({ kind: 'after', step: node.id }, e.currentTarget.getBoundingClientRect())
          }}
        >
          <Plus size={14} strokeWidth={2.25} aria-hidden="true" />
        </button>
      )}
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
          <span className={cx('ps-node-status', meta.pulse && 'is-live')} role="img" title={meta.label} aria-label={meta.label}>
            <i />
          </span>
        )}
      </div>
      <Handle type="source" position={Position.Right} className="ps-handle" />
    </div>
  )
}

export const nodeTypes = { brokoli: NodeCard, brokoliGroup: GroupContainer }
