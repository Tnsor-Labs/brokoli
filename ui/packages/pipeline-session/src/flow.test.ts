import { describe, expect, it } from 'vitest'
import type { PipelineNode } from '@brokoli/api'
import { toFlowEdges, toFlowGraph } from './flow'

const src = (id: string): PipelineNode => ({
  id,
  type: 'source_db',
  name: id,
  config: {},
  position: { x: 0, y: 0 },
})
const sink = (id: string): PipelineNode => ({
  id,
  type: 'sink_db',
  name: id,
  config: {},
  position: { x: 0, y: 0 },
})

function groupPipeline(): { nodes: PipelineNode[]; edges: { from: string; to: string }[] } {
  const group: PipelineNode = {
    id: 'per_table',
    type: 'group',
    name: 'Per table',
    config: { map: { over: 'tables', key: 'table_name' } },
    position: { x: 0, y: 0 },
    collect: 'union',
    nodes: [
      { id: 'read', type: 'code', name: 'Read', config: {}, position: { x: 0, y: 0 } },
      { id: 'shape', type: 'transform', name: 'Shape', config: {}, position: { x: 0, y: 0 } },
    ],
    edges: [{ from: 'read', to: 'shape' }],
  }
  return {
    nodes: [src('tables'), group, sink('sink')],
    edges: [
      { from: 'tables', to: 'per_table' },
      { from: 'per_table', to: 'sink' },
    ],
  }
}

describe('toFlowGraph with mapped groups', () => {
  it('renders a group as a container holding its inner nodes', () => {
    const { nodes, edges } = groupPipeline()
    const graph = toFlowGraph(nodes, edges)

    const container = graph.nodes.find((n) => n.id === 'per_table')!
    expect(container.type).toBe('brokoliGroup')
    expect(container.style?.width).toBeGreaterThan(0)
    expect(container.style?.height).toBeGreaterThan(0)

    // The inner nodes are children of the group, not top-level.
    const read = graph.nodes.find((n) => n.id === 'read')!
    const shape = graph.nodes.find((n) => n.id === 'shape')!
    expect(read.type).toBe('brokoli')
    expect(read.parentId).toBe('per_table')
    expect(read.extent).toBe('parent')
    expect(shape.parentId).toBe('per_table')
    // Children sit below the group's header.
    expect(read.position.y).toBeGreaterThanOrEqual(52)
  })

  it('surfaces the inner edges alongside the top-level ones', () => {
    const { nodes, edges } = groupPipeline()
    const graph = toFlowGraph(nodes, edges)
    expect(graph.edges).toContainEqual({ from: 'read', to: 'shape' })
    expect(graph.edges).toContainEqual({ from: 'tables', to: 'per_table' })
    expect(graph.edges).toContainEqual({ from: 'per_table', to: 'sink' })
  })

  it('does not leak inner nodes to the top level of the flow', () => {
    const { nodes, edges } = groupPipeline()
    const graph = toFlowGraph(nodes, edges)
    const topLevel = graph.nodes
      .filter((n) => !n.parentId)
      .map((n) => n.id)
      .sort()
    expect(topLevel).toEqual(['per_table', 'sink', 'tables'])
  })

  it('nests a group inside another group', () => {
    const inner: PipelineNode = {
      id: 'per_part',
      type: 'group',
      name: 'Per part',
      config: { map: { over: 'parts', key: 'part' } },
      position: { x: 0, y: 0 },
      collect: 'union',
      nodes: [{ id: 'load', type: 'code', name: 'Load', config: {}, position: { x: 0, y: 0 } }],
      edges: [],
    }
    const outer: PipelineNode = {
      id: 'per_table',
      type: 'group',
      name: 'Per table',
      config: { map: { over: 'tables', key: 'tn' } },
      position: { x: 0, y: 0 },
      collect: 'list',
      nodes: [src('parts'), inner],
      edges: [{ from: 'parts', to: 'per_part' }],
    }
    const graph = toFlowGraph([src('tables'), outer], [{ from: 'tables', to: 'per_table' }])

    expect(graph.nodes.find((n) => n.id === 'per_part')!.parentId).toBe('per_table')
    expect(graph.nodes.find((n) => n.id === 'load')!.parentId).toBe('per_part')
    expect(graph.edges).toContainEqual({ from: 'parts', to: 'per_part' })
  })

  it('lays siblings out without overlap, sizing each group to its content', () => {
    // A group with a wider inner subgraph (a per-item condition) must not
    // overlap the group that follows it, nor the sink -- the layout spaces
    // top-level nodes by each group's real container size.
    const perTable: PipelineNode = {
      id: 'per_table',
      type: 'group',
      name: 'Per table',
      config: {},
      position: { x: 0, y: 0 },
      collect: 'union',
      nodes: [
        { id: 'read', type: 'code', name: 'Read', config: {}, position: { x: 0, y: 0 } },
        {
          id: 'gate',
          type: 'condition',
          name: 'Gate',
          config: { expression: 'row_count > 0' },
          position: { x: 0, y: 0 },
        },
        { id: 'keep', type: 'transform', name: 'Keep', config: {}, position: { x: 0, y: 0 } },
        { id: 'skip', type: 'transform', name: 'Skip', config: {}, position: { x: 0, y: 0 } },
        { id: 'both', type: 'union', name: 'Both', config: {}, position: { x: 0, y: 0 } },
      ],
      edges: [
        { from: 'read', to: 'gate' },
        { from: 'gate', to: 'keep', condition: true },
        { from: 'gate', to: 'skip', condition: false },
        { from: 'keep', to: 'both' },
        { from: 'skip', to: 'both' },
      ],
    }
    const graph = toFlowGraph(
      [src('tables'), perTable, sink('sink')],
      [
        { from: 'tables', to: 'per_table' },
        { from: 'per_table', to: 'sink' },
      ],
    )

    const box = (id: string) => {
      const n = graph.nodes.find((f) => f.id === id)!
      const w = Number(n.style?.width) || 220
      const h = Number(n.style?.height) || 64
      return {
        x1: n.position.x,
        y1: n.position.y,
        x2: n.position.x + w,
        y2: n.position.y + h,
        parent: n.parentId,
      }
    }
    const overlaps = (a: ReturnType<typeof box>, b: ReturnType<typeof box>) =>
      a.x1 < b.x2 && b.x1 < a.x2 && a.y1 < b.y2 && b.y1 < a.y2

    // No two top-level siblings overlap.
    const top = ['tables', 'per_table', 'sink'].map(box)
    for (let i = 0; i < top.length; i++)
      for (let j = i + 1; j < top.length; j++) expect(overlaps(top[i], top[j])).toBe(false)

    // Every inner node fits inside the group container's content area.
    const container = box('per_table')
    for (const id of ['read', 'gate', 'keep', 'skip', 'both']) {
      const child = box('' + id)
      expect(child.parent).toBe('per_table')
      // Child coords are relative to the parent; they must sit within its box.
      expect(child.x2).toBeLessThanOrEqual(container.x2 - container.x1 + 1)
      expect(child.y2).toBeLessThanOrEqual(container.y2 - container.y1 + 1)
      expect(child.y1).toBeGreaterThanOrEqual(52) // below the header
    }
  })

  it('leaves a group-free pipeline flat', () => {
    const graph = toFlowGraph([src('a'), sink('b')], [{ from: 'a', to: 'b' }])
    expect(graph.nodes.every((n) => n.type === 'brokoli' && !n.parentId)).toBe(true)
    expect(graph.nodes.map((n) => n.id).sort()).toEqual(['a', 'b'])
  })
})

describe('the label of an edge', () => {
  it('is its branch or the ports that it names', () => {
    const edges = [
      { from: 'a', to: 'b' },
      { from: 'a', to: 'b', condition: false },
      { from: 'a', to: 'b', from_port: 'orders' },
      { from: 'a', to: 'b', to_port: 'paid' },
      { from: 'a', to: 'b', from_port: 'orders', to_port: 'paid' },
    ]
    expect(toFlowEdges(edges).map((e) => e.label)).toEqual([
      undefined,
      'false',
      'orders',
      'to paid',
      'orders to paid',
    ])
  })

  it('is beside that of another edge between the same nodes', () => {
    const edges = [
      { from: 'a', to: 'b', from_port: 'orders' },
      { from: 'a', to: 'b', from_port: 'refunds' },
      { from: 'a', to: 'c', from_port: 'refunds' },
    ]
    const styles = toFlowEdges(edges).map((e) => [e.labelStyle, e.labelBgStyle])
    const at = (y: number) => ({ transform: `translateY(${y}px)` })
    expect(styles).toEqual([
      [at(-10), at(-10)],
      [at(10), at(10)],
      [undefined, undefined],
    ])
  })
})
