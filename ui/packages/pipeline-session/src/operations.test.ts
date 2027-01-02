import { describe, expect, it } from 'vitest'
import type { PipelineEdge, PipelineNode } from '@brokoli/api'
import { CATALOG, catalogEntry } from './catalog'
import { connectionProblem, NODE_WIDTH } from './document'
import { addStep, fits, pasteSteps, pickSteps, removeSteps, type Graph } from './operations'

const step = (id: string, type: string, x = 0, y = 0, more: Partial<PipelineNode> = {}) =>
  ({ id, type, name: id, config: {}, position: { x, y }, ...more }) as PipelineNode
const line = (edges: PipelineEdge[]) => edges.map((e) => `${e.from}>${e.to}`)
const row: Graph = {
  nodes: [
    step('read', 'source_file'),
    step('clean', 'transform', 310),
    step('write', 'sink_file', 620),
  ],
  edges: [
    { from: 'read', to: 'clean' },
    { from: 'clean', to: 'write' },
  ],
}

/** Each connection of a graph is one that a person may make. */
function sound({ nodes, edges }: Graph) {
  edges.forEach((e, i) =>
    expect(
      connectionProblem(
        nodes,
        edges.filter((_, j) => j !== i),
        e.from,
        e.to,
      ),
    ).toBeNull(),
  )
  expect(new Set(nodes.map((n) => n.id)).size).toBe(nodes.length)
}

describe('adding a step', () => {
  it('after another: to its right, and connected', () => {
    const got = addStep({ nodes: [row.nodes[0]], edges: [] }, 'transform', {
      kind: 'after',
      step: 'read',
    })
    expect(line(got.edges)).toEqual([`read>${got.id}`])
    expect(got.nodes[1].position).toEqual({ x: NODE_WIDTH + 90, y: 0 })
    sound(got)
  })

  it('before another: to its left, and connected', () => {
    const got = addStep({ nodes: [row.nodes[2]], edges: [] }, 'source_db', {
      kind: 'before',
      step: 'write',
    })
    expect(line(got.edges)).toEqual([`${got.id}>write`])
    expect(got.nodes[1].position.x).toBe(620 - NODE_WIDTH - 90)
  })

  it('where the connection was let go', () => {
    const got = addStep(row, 'code', { kind: 'after', step: 'read', at: { x: 7, y: 400 } })
    expect(got.nodes.at(-1)!.position).toEqual({ x: 7, y: 400 })
  })

  it('into a connection: what follows makes room', () => {
    const got = addStep(row, 'quality_check', { kind: 'into', edge: 0 })
    expect(line(got.edges)).toEqual([`read>${got.id}`, `${got.id}>clean`, 'clean>write'])
    const x = (id: string) => got.nodes.find((n) => n.id === id)!.position.x
    expect([x('read'), x(got.id), x('clean'), x('write')]).toEqual([0, 310, 620, 930])
    sound(got)
  })

  it('into a connection: keeps the branch on the first half and the named input on the second', () => {
    const graph: Graph = {
      nodes: [
        step('if', 'condition'),
        step('task', 'task', 900, 0, { interface: { inputs: { paid: {}, open: {} } } as never }),
      ],
      edges: [{ from: 'if', to: 'task', condition: false, to_port: 'paid' }],
    }
    const got = addStep(graph, 'transform', { kind: 'into', edge: 0 })
    expect(got.edges).toEqual([
      { from: 'if', to: got.id, condition: false },
      { from: got.id, to: 'task', to_port: 'paid' },
    ])
    expect(got.nodes[1].position.x).toBe(900) // there was room
  })

  it('asks when there is more than one way to connect', () => {
    const got = addStep({ nodes: [step('if', 'condition')], edges: [] }, 'transform', {
      kind: 'after',
      step: 'if',
    })
    expect(got.ask).toEqual({ from: 'if', to: got.id })
    expect(got.edges).toEqual([])
  })

  it('offers only types that fit', () => {
    const types = (place: Parameters<typeof fits>[1]) =>
      CATALOG.filter((e) => fits(e, place)).map((e) => e.type)
    expect(types({ kind: 'after', step: 'a' })).not.toContain('source_db')
    expect(types({ kind: 'before', step: 'a' })).not.toContain('sink_db')
    for (const type of types({ kind: 'into', edge: 0 }))
      expect(catalogEntry(type)).toMatchObject({ input: true, output: true })
    expect(types({ kind: 'canvas' })).toHaveLength(CATALOG.length)
  })
})

describe('removing steps', () => {
  it('keeps a line whole', () => {
    expect(line(removeSteps(row, ['clean']).edges)).toEqual(['read>write'])
  })

  it('does not connect what may not be connected, or what is not a line', () => {
    const fork: Graph = {
      nodes: [...row.nodes, step('other', 'sink_file')],
      edges: [...row.edges, { from: 'clean', to: 'other' }],
    }
    expect(removeSteps(fork, ['clean']).edges).toEqual([])
    expect(removeSteps(row, ['read', 'clean']).edges).toEqual([])
    const twice: Graph = {
      nodes: row.nodes.map((n) => (n.id === 'write' ? { ...n, type: 'union' } : n)),
      edges: [...row.edges, { from: 'read', to: 'write' }],
    }
    expect(line(removeSteps(twice, ['clean']).edges)).toEqual(['read>write'])
  })

  it('does not turn a branch into a plain connection', () => {
    const graph: Graph = {
      nodes: [step('a', 'source_file'), step('if', 'condition'), step('b', 'sink_file')],
      edges: [
        { from: 'a', to: 'if' },
        { from: 'if', to: 'b', condition: true },
      ],
    }
    expect(removeSteps(graph, ['if']).edges).toEqual([])
  })
})

describe('copying steps', () => {
  it('copies the connections between them, with new ids and names of their own', () => {
    const got = pasteSteps(row, pickSteps(row, ['read', 'clean']))
    const [read, clean] = got.ids
    expect(line(got.edges)).toEqual(['read>clean', 'clean>write', `${read}>${clean}`])
    expect(got.nodes.slice(3).map((n) => n.name)).toEqual(['read 2', 'clean 2'])
    sound(got)
    const again = pasteSteps(got, pickSteps(row, ['read', 'clean']))
    expect(new Set(again.nodes.map((n) => `${n.position.x},${n.position.y}`)).size).toBe(7)
    expect(again.nodes.at(-1)!.name).toBe('clean 3')
  })

  it('keeps every field of a step, also those the editor does not show', () => {
    const typed = { interface: { x: 1 }, capabilities: ['source'] } as Partial<PipelineNode>
    const graph = { nodes: [step('a', 'task', 0, 0, typed)], edges: [] }
    expect(pasteSteps(graph, graph).nodes[1]).toMatchObject(typed)
  })

  it('puts them where the pointer is, and leaves the originals alone', () => {
    const before = JSON.stringify(row)
    const got = pasteSteps(row, pickSteps(row, ['clean', 'write']), { x: 50, y: 500 })
    expect(got.nodes.slice(3).map((n) => n.position)).toEqual([
      { x: 50, y: 500 },
      { x: 360, y: 500 },
    ])
    got.nodes[3].config.changed = true
    expect(JSON.stringify(row)).toBe(before)
  })
})
