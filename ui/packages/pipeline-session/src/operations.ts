import type { PipelineEdge, PipelineNode } from '@brokoli/api'
import type { CatalogEntry } from './catalog'
import {
  connectionProblem,
  createNode,
  newNodeId,
  nextFreePosition,
  portChoices,
  NODE_HEIGHT,
  NODE_WIDTH,
} from './document'

/*
 * What a person does to a graph, as functions from one graph to the next.
 * Like document.ts there is no React here. Each result is one undo step.
 */

export type Graph = { nodes: PipelineNode[]; edges: PipelineEdge[] }
export type Point = { x: number; y: number }

/** Where a new step goes: on the canvas, after or before a step, or into a connection. */
export type Place =
  | { kind: 'canvas'; at?: Point }
  | { kind: 'after' | 'before'; step: string; at?: Point }
  | { kind: 'into'; edge: number }

/** From the left edge of one column to the left edge of the next. */
const COLUMN = NODE_WIDTH + 90

/** Whether a step of this type can be put there. */
export function fits(entry: Pick<CatalogEntry, 'input' | 'output'>, place: Place): boolean {
  if (place.kind === 'after') return entry.input
  if (place.kind === 'before') return entry.output
  return place.kind === 'canvas' || (entry.input && entry.output)
}

/** The steps that come after one, with it. */
function following(edges: PipelineEdge[], from: string): Set<string> {
  const found = new Set([from])
  for (const id of found) for (const e of edges) if (e.from === id) found.add(e.to)
  return found
}

/**
 * Adds a step. It is connected when there is only one way to do that; when
 * there is more than one (the branch of an If / Else, a step with named
 * inputs) `ask` says which two steps the person has to decide about.
 */
export function addStep(
  graph: Graph,
  type: string,
  place: Place,
  centre?: Point,
): Graph & { id: string; ask?: { from: string; to: string } } {
  const ids = graph.nodes.map((n) => n.id)
  const byId = new Map(graph.nodes.map((n) => [n.id, n]))

  if (place.kind === 'canvas') {
    const node = createNode(type, place.at ?? nextFreePosition(graph.nodes, centre), ids)
    return { nodes: [...graph.nodes, node], edges: graph.edges, id: node.id }
  }

  if (place.kind === 'into') {
    const edge = graph.edges[place.edge]
    const from = byId.get(edge.from)!
    const to = byId.get(edge.to)!
    // Half way between its neighbours; what follows makes room when there is too little.
    const x = Math.max(from.position.x + COLUMN, Math.round((from.position.x + to.position.x) / 2))
    const node = createNode(type, { x, y: Math.round((from.position.y + to.position.y) / 2) }, ids)
    const room = x + COLUMN - to.position.x
    const moved = room > 0 ? following(graph.edges, to.id) : new Set<string>()
    const { to: _to, to_port, ...start } = edge
    return {
      nodes: [
        ...graph.nodes.map((n) =>
          moved.has(n.id) ? { ...n, position: { x: n.position.x + room, y: n.position.y } } : n,
        ),
        node,
      ],
      edges: graph.edges.flatMap((e, i) =>
        i === place.edge
          ? [
              { ...start, to: node.id },
              { from: node.id, to: edge.to, ...(to_port && { to_port }) },
            ]
          : [e],
      ),
      id: node.id,
    }
  }

  const beside = byId.get(place.step)!
  const side = place.kind === 'after' ? COLUMN : -COLUMN
  const at =
    place.at ?? nextFreePosition(graph.nodes, { x: beside.position.x + side, y: beside.position.y })
  const node = createNode(type, at, ids)
  const nodes = [...graph.nodes, node]
  const edge =
    place.kind === 'after' ? { from: beside.id, to: node.id } : { from: node.id, to: beside.id }
  const choices = portChoices(nodes, graph.edges, edge.from, edge.to)
  const source = place.kind === 'after' ? beside : node
  if (source.type === 'condition' || choices.length > 1)
    return { nodes, edges: graph.edges, id: node.id, ask: edge }
  const allowed = !connectionProblem(nodes, graph.edges, edge.from, edge.to)
  return {
    nodes,
    edges: allowed ? [...graph.edges, { ...edge, ...choices[0] }] : graph.edges,
    id: node.id,
  }
}

/**
 * Removes steps and their connections. When one step in the middle of a line
 * goes, its neighbours are connected, so the line stays whole.
 */
export function removeSteps(graph: Graph, ids: Iterable<string>): Graph {
  const gone = new Set(ids)
  const nodes = graph.nodes.filter((n) => !gone.has(n.id))
  const edges = graph.edges.filter((e) => !gone.has(e.from) && !gone.has(e.to))
  if (gone.size !== 1) return { nodes, edges }
  const before = graph.edges.filter((e) => gone.has(e.to))
  const after = graph.edges.filter((e) => gone.has(e.from))
  if (before.length !== 1 || after.length !== 1 || after[0].condition !== undefined)
    return { nodes, edges }
  const { to: _to, to_port: _port, ...start } = before[0]
  const { to, to_port } = after[0]
  if (connectionProblem(nodes, edges, start.from, to)) return { nodes, edges }
  return { nodes, edges: [...edges, { ...start, to, ...(to_port && { to_port }) }] }
}

/** The steps with these ids and the connections between them. */
export function pickSteps(graph: Graph, ids: Iterable<string>): Graph {
  const wanted = new Set(ids)
  return structuredClone({
    nodes: graph.nodes.filter((n) => wanted.has(n.id)),
    edges: graph.edges.filter((e) => wanted.has(e.from) && wanted.has(e.to)),
  })
}

/** Adds copies of steps, connected to each other as the originals are, and gives the ids of the copies. */
export function pasteSteps(graph: Graph, picked: Graph, at?: Point): Graph & { ids: string[] } {
  if (!picked.nodes.length) return { ...graph, ids: [] }
  const taken = new Set(graph.nodes.map((n) => n.id))
  const names = new Set(graph.nodes.map((n) => n.name))
  const renamed = new Map<string, string>()
  const left = Math.min(...picked.nodes.map((n) => n.position.x))
  const top = Math.min(...picked.nodes.map((n) => n.position.y))
  let shift = at ? { x: at.x - left, y: at.y - top } : { x: 40, y: NODE_HEIGHT + 46 }
  const covered = (by: Point) =>
    picked.nodes.some((p) =>
      graph.nodes.some(
        (n) => n.position.x === p.position.x + by.x && n.position.y === p.position.y + by.y,
      ),
    )
  while (covered(shift)) shift = { x: shift.x + 40, y: shift.y + 40 }
  const copies = structuredClone(picked.nodes).map((node) => {
    const id = newNodeId(taken)
    taken.add(id)
    renamed.set(node.id, id)
    let name = node.name
    for (let i = 2; names.has(name); i++) name = `${node.name} ${i}`
    names.add(name)
    return {
      ...node,
      id,
      name,
      position: {
        x: Math.round(node.position.x + shift.x),
        y: Math.round(node.position.y + shift.y),
      },
    }
  })
  return {
    nodes: [...graph.nodes, ...copies],
    edges: [
      ...graph.edges,
      ...picked.edges.map((e) => ({ ...e, from: renamed.get(e.from)!, to: renamed.get(e.to)! })),
    ],
    ids: [...renamed.values()],
  }
}
