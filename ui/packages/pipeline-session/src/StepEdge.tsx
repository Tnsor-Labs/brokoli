import { BaseEdge, EdgeLabelRenderer, getSmoothStepPath, type Edge, type EdgeProps } from '@xyflow/react'
import { Plus, X } from 'lucide-react'
import { cx } from '@brokoli/ui'
import { useCanvasActions } from './editor/canvasActions'
import type { FlowEdgeData } from './flow'

/**
 * A connection. In the editor it has two buttons in its middle while it is
 * pointed at or selected: put a step in between, and remove it.
 */
export function StepEdge(props: EdgeProps<Edge<FlowEdgeData, 'step'>>) {
  const { sourceX, sourceY, targetX, targetY, sourcePosition, targetPosition, data, selected } = props
  const actions = useCanvasActions()
  const [path, x, y] = getSmoothStepPath({ sourceX, sourceY, targetX, targetY, sourcePosition, targetPosition, borderRadius: 10 })
  const shift = data?.shift ?? 0
  return (
    <>
      <BaseEdge id={props.id} path={path} markerEnd={props.markerEnd} interactionWidth={28} />
      <EdgeLabelRenderer>
        <div
          className={cx('ps-edge-middle nodrag nopan', selected && 'is-selected', data?.hovered && 'is-hovered')}
          style={{ transform: `translate(-50%, -50%) translate(${x}px, ${y + shift}px)` }}
          data-edge={props.id}
        >
          {data?.text && <span className={cx('ps-edge-label', data.tone && `is-${data.tone}`)}>{data.text}</span>}
          {actions && data && (
            <span className="ps-edge-actions">
              <button
                type="button"
                aria-label="Add a step in this connection"
                title="Add a step here"
                onClick={(e) => actions.add({ kind: 'into', edge: data.index }, e.currentTarget.getBoundingClientRect())}
              >
                <Plus size={13} strokeWidth={2.25} aria-hidden="true" />
              </button>
              <button type="button" aria-label="Remove this connection" title="Remove (Delete)" onClick={() => actions.removeEdge(data.index)}>
                <X size={13} strokeWidth={2.25} aria-hidden="true" />
              </button>
            </span>
          )}
        </div>
      </EdgeLabelRenderer>
    </>
  )
}

export const edgeTypes = { step: StepEdge }
