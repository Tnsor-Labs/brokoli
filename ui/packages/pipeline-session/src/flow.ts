import { MarkerType, type Edge } from '@xyflow/react'
import type { PipelineEdge, PipelineNode } from '@brokoli/api'
import type { FlowNode, NodeCardData } from './NodeCard'
import { arrangeStacked, autoLayout, NODE_HEIGHT, NODE_WIDTH } from './document'

/*
 * React Flow is a view of the document, never the document itself. These
 * helpers build view objects from domain objects; the reverse direction
 * only ever reads ids and positions back.
 */

export const edgeId = (e: PipelineEdge, index: number) => `${e.from}->${e.to}#${index}`

export function toFlowNodes(
  nodes: PipelineNode[],
  extra: (node: PipelineNode) => Partial<NodeCardData> = () => ({}),
  selected?: string | null,
): FlowNode[] {
  return nodes.map((node) => ({
    id: node.id,
    type: 'brokoli',
    position: node.position ?? { x: 0, y: 0 },
    data: { node, ...extra(node) },
    selected: selected === node.id,
  }))
}

/*
 * Mapped groups (ADR-050 phase 2). A group node carries its own subgraph in
 * `node.nodes`/`node.edges`; render it as a React Flow container (parentId)
 * holding its inner nodes, so the read-only graph shows the authored
 * structure. The reserved header and the padding around the inner subgraph.
 */
const GROUP_HEADER = 52
const GROUP_PAD = 30

type BuiltGraph = { nodes: FlowNode[]; edges: PipelineEdge[] }

function buildPositioned(
  positioned: PipelineNode[],
  edges: PipelineEdge[],
  extra: (node: PipelineNode) => Partial<NodeCardData>,
  selected: string | null | undefined,
  parentId?: string,
): BuiltGraph {
  const flowNodes: FlowNode[] = []
  const allEdges: PipelineEdge[] = [...edges]
  for (const node of positioned) {
    const flowNode: FlowNode = {
      id: node.id,
      type: node.type === 'group' ? 'brokoliGroup' : 'brokoli',
      position: node.position ?? { x: 0, y: 0 },
      data: { node, ...extra(node) },
      selected: selected === node.id,
      ...(parentId ? { parentId, extent: 'parent' as const } : {}),
    }
    if (node.type === 'group' && node.nodes && node.nodes.length) {
      // Inner nodes carry absolute positions from the SDK's own layout, which
      // do not sit sensibly inside the container -- re-lay-out the subgraph
      // relative to it instead.
      const innerPositioned = autoLayout(node.nodes, node.edges ?? [])
      const inner = buildPositioned(innerPositioned, node.edges ?? [], extra, selected, node.id)
      const direct = inner.nodes.filter((c) => c.parentId === node.id)
      // Drop the inner subgraph below the group's header.
      for (const child of direct)
        child.position = { x: child.position.x, y: child.position.y + GROUP_HEADER }
      const span = (c: FlowNode, size: 'width' | 'height') =>
        size === 'width'
          ? c.position.x + (Number(c.style?.width) || NODE_WIDTH)
          : c.position.y + (Number(c.style?.height) || NODE_HEIGHT)
      flowNode.style = {
        width: Math.max(NODE_WIDTH, ...direct.map((c) => span(c, 'width'))) + GROUP_PAD,
        height:
          Math.max(NODE_HEIGHT + GROUP_HEADER, ...direct.map((c) => span(c, 'height'))) + GROUP_PAD,
      }
      flowNodes.push(flowNode, ...inner.nodes)
      allEdges.push(...inner.edges)
    } else {
      flowNodes.push(flowNode)
    }
  }
  return { nodes: flowNodes, edges: allEdges }
}

/**
 * Build the read-only React Flow view of a pipeline, expanding each mapped
 * group into a container holding its inner subgraph (recursively). Returns
 * both the flow nodes and the full edge list (top-level plus every group's
 * inner edges), so the caller feeds the edges straight to `toFlowEdges`.
 */
export function toFlowGraph(
  nodes: PipelineNode[],
  edges: PipelineEdge[],
  extra: (node: PipelineNode) => Partial<NodeCardData> = () => ({}),
  selected?: string | null,
): BuiltGraph {
  // Top-level nodes keep their stored layout (only a stacked pipeline, built
  // from code, is arranged), exactly as the non-group graph did; group inner
  // subgraphs are laid out relative to their container by buildPositioned.
  return buildPositioned(arrangeStacked(nodes, edges), edges, extra, selected)
}

export type FlowEdgeData = { index: number; condition?: boolean }

export function toFlowEdges(
  edges: PipelineEdge[],
  statuses?: Record<string, string>,
  selected?: string | null,
  marks?: Record<string, 'added' | 'removed'>,
): Edge<FlowEdgeData>[] {
  return edges.map((e, index) => {
    const mark = marks?.[`${e.from}->${e.to}`]
    const id = edgeId(e, index)
    const flowing =
      statuses &&
      statuses[e.from] &&
      ['success', 'completed', 'succeeded'].includes(statuses[e.from]) &&
      statuses[e.to] === 'running'
    return {
      id,
      source: e.from,
      target: e.to,
      type: 'smoothstep',
      selected: selected === id,
      animated: Boolean(flowing),
      markerEnd: { type: MarkerType.ArrowClosed, width: 16, height: 16 },
      data: { index, condition: e.condition },
      label: e.condition === undefined ? undefined : e.condition ? 'true' : 'false',
      className:
        [
          e.condition === false ? 'is-false-branch' : e.condition === true ? 'is-true-branch' : '',
          mark ? `is-diff-${mark}` : '',
        ]
          .filter(Boolean)
          .join(' ') || undefined,
      labelBgPadding: [6, 3] as [number, number],
      labelBgBorderRadius: 4,
    }
  })
}
