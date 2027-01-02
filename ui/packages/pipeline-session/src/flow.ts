import { MarkerType, type Edge } from '@xyflow/react'
import type { PipelineEdge, PipelineNode } from '@brokoli/api'
import type { FlowNode, NodeCardData } from './NodeCard'
import { arrangeStacked, NODE_HEIGHT, NODE_WIDTH } from './document'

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
const GROUP_PAD = 24
const COL_GAP = 80
const ROW_GAP = 36

type BuiltGraph = { nodes: FlowNode[]; edges: PipelineEdge[] }
type LevelResult = BuiltGraph & { width: number; height: number }

/*
 * Lay one level of the graph out left-to-right by layer, spacing nodes by
 * their ACTUAL size. A group is measured as its own container (its inner
 * subgraph, laid out the same way, plus the header and padding), so a large
 * group never overlaps its neighbours the way a fixed node size would. The
 * inner nodes are emitted as the container's React Flow children (parentId),
 * positioned relative to it, below the header. Returns the level's own flow
 * nodes and every descendant, the full edge list, and the level's content
 * size so the caller (an enclosing group) can size and place it.
 */
function layoutLevel(
  nodes: PipelineNode[],
  edges: PipelineEdge[],
  extra: (node: PipelineNode) => Partial<NodeCardData>,
  selected: string | null | undefined,
  parentId?: string,
): LevelResult {
  type Measured = {
    flow: FlowNode
    w: number
    h: number
    descendants: FlowNode[]
    innerEdges: PipelineEdge[]
  }
  const measured = new Map<string, Measured>()
  for (const node of nodes) {
    const flow: FlowNode = {
      id: node.id,
      type: node.type === 'group' ? 'brokoliGroup' : 'brokoli',
      position: { x: 0, y: 0 },
      data: { node, ...extra(node) },
      selected: selected === node.id,
      ...(parentId ? { parentId, extent: 'parent' as const } : {}),
    }
    if (node.type === 'group' && node.nodes && node.nodes.length) {
      const sub = layoutLevel(node.nodes, node.edges ?? [], extra, selected, node.id)
      // The inner subgraph sits inside the padding, below the header.
      for (const child of sub.nodes)
        if (child.parentId === node.id)
          child.position = { x: child.position.x + GROUP_PAD, y: child.position.y + GROUP_HEADER }
      const w = sub.width + GROUP_PAD * 2
      const h = sub.height + GROUP_HEADER + GROUP_PAD
      flow.style = { width: w, height: h }
      measured.set(node.id, { flow, w, h, descendants: sub.nodes, innerEdges: sub.edges })
    } else {
      measured.set(node.id, {
        flow,
        w: NODE_WIDTH,
        h: NODE_HEIGHT,
        descendants: [],
        innerEdges: [],
      })
    }
  }

  // Longest-path layering over this level's own edges (Kahn).
  const ids = new Set(nodes.map((n) => n.id))
  const indeg = new Map(nodes.map((n) => [n.id, 0]))
  const succ = new Map(nodes.map((n) => [n.id, [] as string[]]))
  for (const e of edges) {
    if (!ids.has(e.from) || !ids.has(e.to)) continue
    indeg.set(e.to, (indeg.get(e.to) ?? 0) + 1)
    succ.get(e.from)!.push(e.to)
  }
  const layer = new Map<string, number>()
  const queue = nodes.filter((n) => !indeg.get(n.id)).map((n) => n.id)
  queue.forEach((id) => layer.set(id, 0))
  while (queue.length) {
    const id = queue.shift()!
    for (const next of succ.get(id)!) {
      layer.set(next, Math.max(layer.get(next) ?? 0, (layer.get(id) ?? 0) + 1))
      indeg.set(next, indeg.get(next)! - 1)
      if (indeg.get(next) === 0) queue.push(next)
    }
  }
  for (const n of nodes) if (!layer.has(n.id)) layer.set(n.id, 0) // a cycle (server refuses) -> column 0

  const columns: string[][] = []
  for (const n of nodes) (columns[layer.get(n.id)!] ??= []).push(n.id)

  // Column x by the running width of the columns before it; node y stacked
  // within its column, every column centred on the tallest.
  const colWidth = columns.map((col) => Math.max(...col.map((id) => measured.get(id)!.w)))
  const colHeight = columns.map(
    (col) =>
      col.reduce((s, id) => s + measured.get(id)!.h, 0) + Math.max(0, col.length - 1) * ROW_GAP,
  )
  const maxColHeight = Math.max(0, ...colHeight)
  let x = 0
  columns.forEach((col, c) => {
    let y = (maxColHeight - colHeight[c]) / 2
    for (const id of col) {
      const m = measured.get(id)!
      m.flow.position = { x, y }
      y += m.h + ROW_GAP
    }
    x += colWidth[c] + COL_GAP
  })

  const flowNodes: FlowNode[] = []
  const allEdges: PipelineEdge[] = [...edges]
  for (const n of nodes) {
    const m = measured.get(n.id)!
    flowNodes.push(m.flow, ...m.descendants) // parent before its children, as React Flow needs
    allEdges.push(...m.innerEdges)
  }
  return {
    nodes: flowNodes,
    edges: allEdges,
    width: Math.max(0, x - COL_GAP),
    height: maxColHeight,
  }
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
  // A group-free pipeline keeps its stored layout (only a stacked pipeline,
  // built from code, is arranged), exactly as before. A pipeline with a group
  // is laid out size-aware, since a group container is far larger than a node
  // and the stored layout -- if any -- assumes node-sized boxes.
  if (!nodes.some((node) => node.type === 'group')) {
    return { nodes: toFlowNodes(arrangeStacked(nodes, edges), extra, selected), edges }
  }
  const level = layoutLevel(nodes, edges, extra, selected)
  return { nodes: level.nodes, edges: level.edges }
}

/** What an edge that names ports connects: "orders", "to paid" or "orders to paid". */
function portLabel(e: PipelineEdge) {
  return [e.from_port, e.to_port && `to ${e.to_port}`].filter(Boolean).join(' ') || undefined
}

const LABEL_HEIGHT = 20

export type FlowEdgeData = {
  /** Its place in the pipeline's list of edges. */
  index: number
  /** The branch or the ports it stands for. */
  text?: string
  tone?: 'true' | 'false'
  /** Moves the text off the texts of other edges on the same line. */
  shift?: number
  hovered?: boolean
  [key: string]: unknown
}

export function toFlowEdges(
  edges: PipelineEdge[],
  statuses?: Record<string, string>,
  selected?: string | null,
  marks?: Record<string, 'added' | 'removed'>,
  hovered?: string | null,
): Edge<FlowEdgeData, 'step'>[] {
  const line = (e: PipelineEdge) => `${e.from}->${e.to}`
  // Edges that connect other ports of the same two nodes are one line, with
  // their labels in a stack on it.
  const onLine = new Map<string, PipelineEdge[]>()
  for (const e of edges) onLine.set(line(e), [...(onLine.get(line(e)) ?? []), e])
  return edges.map((e, index) => {
    const parallel = onLine.get(line(e))!
    const shift = (parallel.indexOf(e) - (parallel.length - 1) / 2) * LABEL_HEIGHT
    const mark = marks?.[line(e)]
    const id = edgeId(e, index)
    const branch = e.condition === undefined ? undefined : e.condition ? 'true' : 'false'
    const flowing =
      statuses &&
      statuses[e.from] &&
      ['success', 'completed', 'succeeded'].includes(statuses[e.from]) &&
      statuses[e.to] === 'running'
    return {
      id,
      source: e.from,
      target: e.to,
      type: 'step',
      selected: selected === id,
      animated: Boolean(flowing),
      markerEnd: { type: MarkerType.ArrowClosed, width: 16, height: 16 },
      data: {
        index,
        text: branch ?? portLabel(e),
        ...(branch && { tone: branch }),
        ...(shift && { shift }),
        ...(hovered === id && { hovered: true }),
      },
      className:
        [branch ? `is-${branch}-branch` : '', mark ? `is-diff-${mark}` : '']
          .filter(Boolean)
          .join(' ') || undefined,
    }
  })
}
