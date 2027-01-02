import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { applyNodeChanges, type Connection, type EdgeChange, type NodeChange } from '@xyflow/react'
import type { PipelineEdge } from '@brokoli/api'
import { autoLayout, connectionProblem, portChoices } from '../document'
import { toFlowEdges } from '../flow'
import type { FlowNode, NodeCardData } from '../NodeCard'
import {
  addStep,
  pasteSteps,
  pickSteps,
  removeSteps,
  type Graph,
  type Place,
  type Point,
} from '../operations'
import type { useDocument } from './useDocument'

/** What is selected: any number of steps, or one connection. */
export type Selection = { steps: ReadonlySet<string>; edge: string | null }
const NOTHING: Selection = { steps: new Set(), edge: null }
const only = (...ids: string[]): Selection => ({ steps: new Set(ids), edge: null })

/** Kept outside the page, so steps can be copied from one pipeline to another. */
let clipboard: Graph | null = null

/**
 * The graph as the canvas shows it, and everything a person can do to it.
 * The document stays the truth: what React Flow reports is turned into a
 * change of the document, or of the selection.
 */
export function useGraph({
  document: { doc, docRef, change },
  readonly,
  layoutIsSaved,
  cardData,
  statuses,
  onProblem,
  start,
}: {
  document: Pick<ReturnType<typeof useDocument>, 'doc' | 'docRef' | 'change'>
  readonly: boolean
  /** False when moving steps is not an edit, as for a pipeline managed in Git. */
  layoutIsSaved: boolean
  /** What a card shows besides its step. It must keep its identity while nothing changed. */
  cardData: (id: string) => Partial<NodeCardData>
  /** The states of the steps in the run that is shown. */
  statuses?: Record<string, string>
  onProblem: (title: string, why: string) => void
  /** The step to begin with, when a link led to it. */
  start?: string | null
}) {
  const [selection, setSelection] = useState<Selection>(() =>
    start ? { ...NOTHING, steps: new Set([start]) } : NOTHING,
  )
  const [hovered, setHovered] = useState<string | null>(null)
  /** Two steps that can be connected in more than one way: the person decides. */
  const [ask, setAsk] = useState<{ from: string; to: string } | null>(null)
  const [flowNodes, setFlowNodes] = useState<FlowNode[]>([])

  // React Flow keeps measured sizes on its node objects, so they are patched rather than rebuilt.
  useEffect(() => {
    if (!doc) return
    const followed = new Set(doc.edges.map((e) => e.from))
    setFlowNodes((prev) => {
      const byId = new Map(prev.map((n) => [n.id, n]))
      return doc.nodes.map((node) => ({
        ...(byId.get(node.id) ?? { id: node.id, type: 'brokoli' as const }),
        position: node.position,
        data: { node, readonly, hasNext: followed.has(node.id), ...cardData(node.id) },
        selected: selection.steps.has(node.id),
      }))
    })
  }, [doc, cardData, selection.steps, readonly])

  const flowEdges = useMemo(
    () => toFlowEdges(doc?.edges ?? [], statuses, selection.edge, undefined, hovered),
    [doc?.edges, statuses, selection.edge, hovered],
  )

  const graph = (): Graph => ({
    nodes: docRef.current?.nodes ?? [],
    edges: docRef.current?.edges ?? [],
  })
  const put = ({ nodes, edges }: Graph) => change((d) => ({ ...d, nodes, edges }))

  const connect = (c: Connection | { source: string; target: string }) => {
    if (readonly) return
    const { nodes, edges } = graph()
    const [from, to] = [c.source, c.target]
    const problem = connectionProblem(nodes, edges, from, to)
    if (problem) return onProblem('Not connected', problem)
    const choices = portChoices(nodes, edges, from, to)
    if (nodes.find((n) => n.id === from)?.type === 'condition' || choices.length > 1)
      return setAsk({ from, to })
    put({ nodes, edges: [...edges, { from, to, ...choices[0] }] })
  }

  const answer = (edge: Omit<PipelineEdge, 'from' | 'to'>) => {
    if (ask) put({ ...graph(), edges: [...graph().edges, { ...ask, ...edge }] })
    setAsk(null)
  }

  const add = (type: string, place: Place, centre?: Point) => {
    if (readonly) return
    const added = addStep(graph(), type, place, centre)
    put(added)
    setSelection(only(added.id))
    if (added.ask) setAsk(added.ask)
  }

  const removeEdge = (index: number) => {
    if (readonly) return
    const { nodes, edges } = graph()
    put({ nodes, edges: edges.filter((_, i) => i !== index) })
    setSelection(NOTHING)
    setHovered(null)
  }

  const remove = () => {
    if (readonly) return
    if (selection.edge) {
      const edge = flowEdges.find((e) => e.id === selection.edge)
      if (edge?.data) removeEdge(edge.data.index)
    } else if (selection.steps.size) {
      put(removeSteps(graph(), selection.steps))
      setSelection(NOTHING)
    }
  }

  const insert = (picked: Graph | null, at?: Point) => {
    if (readonly || !picked?.nodes.length) return
    const { ids, ...next } = pasteSteps(graph(), picked, at)
    put(next)
    setSelection(only(...ids))
  }

  const onNodesChange = (changes: NodeChange<FlowNode>[]) => {
    setFlowNodes((nodes) => applyNodeChanges(changes, nodes))
    const picks = changes.filter((c) => c.type === 'select')
    if (picks.length)
      setSelection((s) => {
        const steps = new Set(s.steps)
        for (const c of picks) steps[c.selected ? 'add' : 'delete'](c.id)
        return { steps, edge: steps.size ? null : s.edge }
      })
    const moved = new Map(
      changes.flatMap((c) =>
        c.type === 'position' && c.position ? [[c.id, c.position] as const] : [],
      ),
    )
    if (moved.size && !readonly)
      change(
        (d) => ({
          ...d,
          nodes: d.nodes.map((n) => {
            const to = moved.get(n.id)
            return to ? { ...n, position: { x: Math.round(to.x), y: Math.round(to.y) } } : n
          }),
        }),
        false,
        !layoutIsSaved,
      )
  }

  const onEdgesChange = (changes: EdgeChange[]) => {
    const picks = changes.filter((c) => c.type === 'select')
    const picked = picks.find((c) => c.selected)
    if (picked) setSelection({ steps: new Set(), edge: picked.id })
    else if (picks.length)
      setSelection((s) => (picks.some((c) => c.id === s.edge) ? { ...s, edge: null } : s))
  }

  const problem = useCallback(
    (from: string, to: string) =>
      connectionProblem(docRef.current?.nodes ?? [], docRef.current?.edges ?? [], from, to),
    [docRef],
  )

  const actions = {
    connect,
    add,
    remove,
    removeEdge,
    copy: () => {
      if (selection.steps.size) clipboard = pickSteps(graph(), selection.steps)
    },
    paste: (at?: Point) => insert(clipboard, at),
    duplicate: () => insert(pickSteps(graph(), selection.steps)),
    arrange: () => {
      if (!readonly)
        change(
          (d) => ({ ...d, nodes: autoLayout(d.nodes, d.edges) }),
          layoutIsSaved,
          !layoutIsSaved,
        )
    },
    /** Call it before steps are dragged, so the whole drag is one undo step. */
    beforeMove: () => !readonly && change((d) => d, layoutIsSaved, !layoutIsSaved),
    select: (...ids: string[]) => setSelection(only(...ids)),
    selectAll: () => setSelection(only(...graph().nodes.map((n) => n.id))),
    clear: () => setSelection(NOTHING),
  }
  /** For what is registered once, such as the keyboard: always the newest. */
  const latest = useRef(actions)
  latest.current = actions

  return {
    ...actions,
    latest,
    selection,
    ask,
    answer,
    cancelAsk: () => setAsk(null),
    flowNodes,
    flowEdges,
    onNodesChange,
    onEdgesChange,
    setHovered,
    problem,
  }
}

export const canPaste = () => Boolean(clipboard)
