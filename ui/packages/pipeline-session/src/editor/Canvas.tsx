import { useEffect, useMemo, useRef, useState, type DragEvent, type MouseEvent as ReactMouseEvent, type RefObject } from 'react'
import { Background, BackgroundVariant, Controls, MiniMap, ReactFlow, SelectionMode, useReactFlow, type FinalConnectionState } from '@xyflow/react'
import '@xyflow/react/dist/style.css'
import { ClipboardPaste, Copy, CopyPlus, LayoutGrid, Plus, Trash2 } from 'lucide-react'
import { ContextMenu, type MenuItem } from '@brokoli/ui'
import { catalogEntry, portsFor } from '../catalog'
import { NODE_HEIGHT, NODE_WIDTH } from '../document'
import { nodeTypes, type FlowNode } from '../NodeCard'
import type { Place, Point } from '../operations'
import { PALETTE_MIME } from '../panels/Palette'
import { StepPicker } from '../panels/StepPicker'
import { edgeTypes } from '../StepEdge'
import { CanvasActionsContext, type CanvasActions } from './canvasActions'
import { canPaste, type useGraph } from './useGraph'
import '../graph.css'

/** Text on a card is readable from here up. A graph that is wider starts at its left edge. */
const READABLE = 0.62
const PADDING = 48

export type CanvasHandle = { centre: () => Point; show: (id: string) => void; fit: () => void }

export function Canvas({
  graph,
  readonly,
  hidden,
  handle,
}: {
  graph: ReturnType<typeof useGraph>
  readonly: boolean
  /** Types of steps that are not offered. */
  hidden: ReadonlySet<string>
  handle: RefObject<CanvasHandle | null>
}) {
  const flow = useReactFlow<FlowNode>()
  const box = useRef<HTMLDivElement>(null)
  const pointer = useRef<Point | null>(null)
  const [picker, setPicker] = useState<{ place: Place; next: DOMRect } | null>(null)
  const [menu, setMenu] = useState<{ at: Point; items: MenuItem[] } | null>(null)
  /** Until somebody moves the view, or a step: then it is theirs. */
  const fitted = useRef(true)
  const { selection } = graph

  const rect = () => box.current!.getBoundingClientRect()
  const centre = () => {
    const r = rect()
    const p = flow.screenToFlowPosition({ x: r.left + r.width / 2, y: r.top + r.height / 2 })
    return { x: p.x - NODE_WIDTH / 2, y: p.y - NODE_HEIGHT / 2 }
  }
  /** The whole graph when its text stays readable, else its beginning. */
  const fit = (duration = 300) => {
    const all = flow.getNodes()
    if (!all.length) return
    fitted.current = true
    const { x, y, width, height } = flow.getNodesBounds(all)
    const r = rect()
    const whole = Math.min((r.width - 2 * PADDING) / width, (r.height - 2 * PADDING) / height)
    const zoom = Math.min(1, Math.max(READABLE, whole))
    void flow.setViewport(
      {
        zoom,
        x: width * zoom > r.width - 2 * PADDING ? PADDING - x * zoom : (r.width - width * zoom) / 2 - x * zoom,
        y: height * zoom > r.height - 2 * PADDING ? PADDING - y * zoom : (r.height - height * zoom) / 2 - y * zoom,
      },
      { duration },
    )
  }
  /** Moves the view when a step is not fully in it, and only as far as needed. */
  const show = (id: string) => {
    const node = flow.getNode(id)
    if (!node || !box.current) return
    const { x, y, zoom } = flow.getViewport()
    const r = rect()
    const off = (start: number, size: number, space: number) =>
      start < PADDING ? PADDING - start : start + size > space - PADDING ? space - PADDING - start - size : 0
    const dx = off(node.position.x * zoom + x, NODE_WIDTH * zoom, r.width)
    const dy = off(node.position.y * zoom + y, NODE_HEIGHT * zoom, r.height)
    if (dx || dy) void flow.setViewport({ x: x + dx, y: y + dy, zoom }, { duration: 200 })
  }
  handle.current = { centre, show, fit }

  // A panel beside or below takes space from the canvas, and gives it back: what was in view stays there.
  const chosen = selection.steps.size === 1 ? [...selection.steps][0] : null
  const settle = useRef(() => {})
  settle.current = () => (chosen ? show(chosen) : fitted.current && fit())
  useEffect(() => {
    const frame = requestAnimationFrame(() => settle.current())
    return () => cancelAnimationFrame(frame)
  }, [chosen])
  useEffect(() => {
    let first = true
    const sizes = new ResizeObserver(() => {
      if (first) first = false
      else settle.current()
    })
    sizes.observe(box.current!)
    return () => sizes.disconnect()
  }, [])

  const actions = useMemo<CanvasActions | null>(
    () =>
      readonly
        ? null
        : {
            add: (place, next) => setPicker({ place, next }),
            removeEdge: (index) => graph.latest.current.removeEdge(index),
            problem: graph.problem,
          },
    [readonly, graph.latest, graph.problem],
  )

  /** A connection let go over empty canvas asks for the step that should be there. */
  const onConnectEnd = (e: MouseEvent | TouchEvent, end: FinalConnectionState) => {
    if (end.toNode || !end.fromNode || !(e.target as Element).closest('.react-flow__pane')) return
    const at = 'changedTouches' in e ? e.changedTouches[0] : e
    const p = flow.screenToFlowPosition({ x: at.clientX, y: at.clientY })
    const after = end.fromHandle?.type === 'source'
    const place: Place = {
      kind: after ? 'after' : 'before',
      step: end.fromNode.id,
      at: { x: Math.round(after ? p.x : p.x - NODE_WIDTH), y: Math.round(p.y - NODE_HEIGHT / 2) },
    }
    setPicker({ place, next: new DOMRect(at.clientX, at.clientY, 0, 0) })
  }

  const onDrop = (e: DragEvent) => {
    const type = e.dataTransfer.getData(PALETTE_MIME)
    if (!type) return
    e.preventDefault()
    const p = flow.screenToFlowPosition({ x: e.clientX, y: e.clientY })
    // Let go on a connection: the step goes in between.
    const on = document
      .elementsFromPoint(e.clientX, e.clientY)
      .map((el) => el.closest<HTMLElement>('.react-flow__edge')?.dataset.id ?? el.closest<HTMLElement>('[data-edge]')?.dataset.edge)
      .find(Boolean)
    const index = graph.flowEdges.find((edge) => edge.id === on)?.data?.index
    const entry = catalogEntry(type)
    graph.add(
      type,
      index !== undefined && entry.input && entry.output
        ? { kind: 'into', edge: index }
        : { kind: 'canvas', at: { x: Math.round(p.x - NODE_WIDTH / 2), y: Math.round(p.y - NODE_HEIGHT / 2) } },
    )
  }

  const openMenu = (e: ReactMouseEvent | MouseEvent, items: MenuItem[]) => {
    e.preventDefault()
    setMenu({ at: { x: e.clientX, y: e.clientY }, items })
  }
  const stepMenu = (e: ReactMouseEvent, node: FlowNode) => {
    const many = selection.steps.has(node.id) && selection.steps.size > 1
    if (!many) graph.select(node.id)
    const what = many ? `${selection.steps.size} steps` : 'step'
    const at = new DOMRect(e.clientX, e.clientY, 0, 0)
    openMenu(e, [
      ...(!many && portsFor(node.data.node).output
        ? [
            {
              id: 'next',
              label: 'Add the next step',
              icon: <Plus size={15} />,
              onSelect: () => setPicker({ place: { kind: 'after', step: node.id }, next: at }),
            },
            'separator' as const,
          ]
        : []),
      // They act on what is selected when they are pressed, which the lines above have just set.
      { id: 'copy', label: `Copy ${what}`, icon: <Copy size={15} />, hint: 'Ctrl C', onSelect: () => graph.latest.current.copy() },
      { id: 'duplicate', label: `Duplicate ${what}`, icon: <CopyPlus size={15} />, hint: 'D', onSelect: () => graph.latest.current.duplicate() },
      'separator',
      { id: 'delete', label: `Delete ${what}`, icon: <Trash2 size={15} />, hint: 'Del', tone: 'danger', onSelect: () => graph.latest.current.remove() },
    ])
  }
  const paneMenu = (e: ReactMouseEvent | MouseEvent) => {
    const p = flow.screenToFlowPosition({ x: e.clientX, y: e.clientY })
    const at = { x: Math.round(p.x), y: Math.round(p.y) }
    const next = new DOMRect(e.clientX, e.clientY, 0, 0)
    openMenu(e, [
      { id: 'add', label: 'Add a step here', icon: <Plus size={15} />, hint: 'A', onSelect: () => setPicker({ place: { kind: 'canvas', at }, next }) },
      { id: 'paste', label: 'Paste', icon: <ClipboardPaste size={15} />, hint: 'Ctrl V', disabled: !canPaste(), onSelect: () => graph.latest.current.paste(at) },
      'separator',
      { id: 'arrange', label: 'Arrange all steps', icon: <LayoutGrid size={15} />, disabled: !graph.flowNodes.length, onSelect: () => (graph.latest.current.arrange(), requestAnimationFrame(() => fit())) },
    ])
  }

  /** "A" opens the list where the pointer is, or in the middle. */
  useEffect(() => {
    if (readonly) return
    const onKey = (e: KeyboardEvent) => {
      const el = e.target as HTMLElement | null
      if (e.key.toLowerCase() !== 'a' || e.ctrlKey || e.metaKey || e.altKey) return
      if (el?.closest('input, textarea, select, [contenteditable="true"], .cm-editor, [role="dialog"], [role="menu"]')) return
      if (document.querySelector('[role="dialog"]')) return
      e.preventDefault()
      const r = box.current!.getBoundingClientRect()
      const at = pointer.current ?? { x: r.left + r.width / 2, y: r.top + r.height / 2 }
      const p = flow.screenToFlowPosition(at)
      setPicker({ place: { kind: 'canvas', at: { x: Math.round(p.x), y: Math.round(p.y) } }, next: new DOMRect(at.x, at.y, 0, 0) })
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [readonly, flow])

  return (
    <CanvasActionsContext.Provider value={actions}>
      <div
        className="ps-canvas"
        ref={box}
        onPointerMove={(e) => (pointer.current = { x: e.clientX, y: e.clientY })}
        onPointerLeave={() => (pointer.current = null)}
        onDragOver={(e) => e.dataTransfer.types.includes(PALETTE_MIME) && e.preventDefault()}
        onDrop={onDrop}
      >
        <ReactFlow<FlowNode, (typeof graph.flowEdges)[number]>
          nodes={graph.flowNodes}
          edges={graph.flowEdges}
          nodeTypes={nodeTypes}
          edgeTypes={edgeTypes}
          onInit={() => fit(0)}
          onNodesChange={graph.onNodesChange}
          onEdgesChange={graph.onEdgesChange}
          onConnect={graph.connect}
          onConnectEnd={onConnectEnd}
          connectionRadius={36}
          isValidConnection={(c) => Boolean(c.source && c.target) && !graph.problem(c.source, c.target)}
          // The view moves by itself too, and then without an event.
          onMoveStart={(e) => e && (fitted.current = false)}
          onNodeDragStart={() => {
            fitted.current = false
            graph.beforeMove()
          }}
          onSelectionDragStart={() => {
            fitted.current = false
            graph.beforeMove()
          }}
          onEdgeMouseEnter={(_, e) => graph.setHovered(e.id)}
          onEdgeMouseLeave={() => graph.setHovered(null)}
          onNodeContextMenu={readonly ? undefined : stepMenu}
          onPaneContextMenu={readonly ? undefined : paneMenu}
          nodesDraggable={!readonly}
          nodesConnectable={!readonly}
          deleteKeyCode={null}
          selectionKeyCode="Shift"
          selectionMode={SelectionMode.Partial}
          multiSelectionKeyCode={['Shift', 'Meta', 'Control']}
          snapToGrid
          snapGrid={[10, 10]}
          minZoom={0.15}
          maxZoom={2}
        >
          <Background variant={BackgroundVariant.Dots} gap={20} size={1} />
          <Controls position="bottom-left" showInteractive={false} />
          {graph.flowNodes.length > 12 && (
            <MiniMap
              position="bottom-right"
              pannable
              zoomable
              style={{ width: 168, height: 104 }}
              nodeBorderRadius={6}
              nodeClassName={(n) => `ps-mini-${catalogEntry((n.data as FlowNode['data']).node.type).family}`}
            />
          )}
        </ReactFlow>
        {picker && (
          <StepPicker
            place={picker.place}
            next={picker.next}
            hidden={hidden}
            onClose={() => setPicker(null)}
            onPick={(type) => {
              setPicker(null)
              graph.add(type, picker.place, centre())
            }}
          />
        )}
        {menu && <ContextMenu label="Actions" at={menu.at} items={menu.items} onClose={() => setMenu(null)} />}
      </div>
    </CanvasActionsContext.Provider>
  )
}
