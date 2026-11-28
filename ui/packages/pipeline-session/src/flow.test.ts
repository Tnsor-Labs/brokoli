import { describe, expect, it } from 'vitest'
import type { PipelineNode } from '@brokoli/api'
import { toFlowGraph } from './flow'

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

  it('leaves a group-free pipeline flat', () => {
    const graph = toFlowGraph([src('a'), sink('b')], [{ from: 'a', to: 'b' }])
    expect(graph.nodes.every((n) => n.type === 'brokoli' && !n.parentId)).toBe(true)
    expect(graph.nodes.map((n) => n.id).sort()).toEqual(['a', 'b'])
  })
})
