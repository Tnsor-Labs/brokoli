import type { Pipeline, PipelineEdge, PipelineNode } from '@brokoli/api'
import { catalogEntry, portsFor } from './catalog'
import { expressionType } from './expression'

/*
 * Pure document logic for the editor. No React here, so every rule is unit
 * tested (document.test.ts).
 *
 * The server decodes a pipeline strictly: an unknown key anywhere (top
 * level, node, edge) is a 400. The editor therefore never builds nodes or
 * edges from scratch for saving. It keeps the objects the server returned
 * and applies edits to them with spreads, so fields the UI does not model
 * (a task node's `interface`, typed `parameters`, `extensions`, edge ports)
 * round-trip untouched, and fields the UI does model never pick up view
 * state such as React Flow's `selected` or `measured`.
 */

export const NODE_WIDTH = 220
export const NODE_HEIGHT = 64

/** Condition grammar, copied from models/pipeline.go supportedConditionExpressions. */
const CONDITION_PATTERNS = [
  /^row_count\s*(==|!=|>=|<=|>|<)\s*\d+$/,
  /^column_exists\(\s*"[^"]+"\s*\)$/,
  /^null_pct\(\s*"[^"]+"\s*\)\s*(==|!=|>=|<=|>|<)\s*(?:\d+(?:\.\d*)?|\.\d+)$/,
  /^(min|max)\(\s*"[^"]+"\s*\)\s*(==|!=|>=|<=|>|<)\s*(?:\d+(?:\.\d*)?|\.\d+)$/,
]

export function isConditionSupported(expression: string) {
  const e = expression.trim()
  return e === 'always_true' || e === 'always_false' || CONDITION_PATTERNS.some((p) => p.test(e))
}

export function newNodeId(existing: Iterable<string>) {
  const taken = new Set(existing)
  for (;;) {
    const id = `n_${crypto.randomUUID().replaceAll('-', '').slice(0, 8)}`
    if (!taken.has(id)) return id
  }
}

export function createNode(
  type: string,
  position: { x: number; y: number },
  existingIds: Iterable<string>,
): PipelineNode {
  return { id: newNodeId(existingIds), type, name: catalogEntry(type).label, config: {}, position }
}

/** Duplicates keep every field of the original (capabilities, interface), with a new id and name. */
export function duplicateNode(node: PipelineNode, existingIds: Iterable<string>): PipelineNode {
  return {
    ...structuredClone(node),
    id: newNodeId(existingIds),
    name: `${node.name} (copy)`,
    position: { x: node.position.x + 40, y: node.position.y + 40 },
  }
}

/**
 * Applies a config patch in one step. Undefined and empty-string values
 * remove the key: Go treats an absent key as "use the default", and for
 * some keys (python_path, node_path) it rejects an empty string outright.
 */
export function patchConfig(config: Record<string, unknown>, patch: Record<string, unknown>) {
  const next = { ...config }
  for (const [key, value] of Object.entries(patch)) {
    if (value === undefined || value === '') delete next[key]
    else next[key] = value
  }
  return next
}

function reaches(edges: PipelineEdge[], from: string, target: string) {
  const out = new Map<string, string[]>()
  for (const e of edges) out.set(e.from, [...(out.get(e.from) ?? []), e.to])
  const seen = new Set<string>()
  const stack = [from]
  while (stack.length) {
    const id = stack.pop()!
    if (id === target) return true
    if (seen.has(id)) continue
    seen.add(id)
    stack.push(...(out.get(id) ?? []))
  }
  return false
}

/**
 * The names an edge has to choose from on one side of a node: none when the
 * node has only the one input or output that every node has.
 */
export function portNames(node: PipelineNode, side: 'inputs' | 'outputs'): string[] {
  const usual = side === 'inputs' ? 'input' : 'result'
  const declared = node.type === 'task' ? node.interface?.[side] : undefined
  const names = Object.keys((declared as Record<string, unknown> | undefined) ?? {}).sort()
  return names.length === 1 && names[0] === usual ? [] : names
}

export type EdgePorts = Pick<PipelineEdge, 'from_port' | 'to_port'>

/** The ports a new edge between two nodes may name; `{}` stands for an edge that names none. */
export function portChoices(
  nodes: PipelineNode[],
  edges: PipelineEdge[],
  from: string,
  to: string,
) {
  const source = nodes.find((n) => n.id === from)
  const target = nodes.find((n) => n.id === to)
  if (!source || !target) return []
  const outputs = portNames(source, 'outputs')
  const inputs = portNames(target, 'inputs')
  const between = edges.filter((e) => e.from === from && e.to === to)
  const choices: EdgePorts[] = []
  for (const output of outputs.length ? outputs : [undefined])
    for (const input of inputs.length ? inputs : [undefined]) {
      // An input takes one edge. A node without named inputs may take each output once.
      const taken = input
        ? edges.some((e) => e.to === to && (e.to_port ?? 'input') === input)
        : between.some((e) => (e.from_port ?? 'result') === (output ?? 'result'))
      if (taken) continue
      choices.push({ ...(output && { from_port: output }), ...(input && { to_port: input }) })
    }
  return choices
}

/** Why a connection is not allowed, or null when it is. */
export function connectionProblem(
  nodes: PipelineNode[],
  edges: PipelineEdge[],
  from: string,
  to: string,
): string | null {
  if (from === to) return 'A node cannot connect to itself.'
  const source = nodes.find((n) => n.id === from)
  const target = nodes.find((n) => n.id === to)
  if (!source || !target) return 'One of these nodes no longer exists.'
  if (!portChoices(nodes, edges, from, to).length)
    return portNames(target, 'inputs').length
      ? `Every input of ${target.name} is connected.`
      : 'These nodes are already connected.'
  const sp = portsFor(source)
  const tp = portsFor(target)
  if (!sp.output) return `${source.name} has no output to connect.`
  if (!tp.input) return `${target.name} does not take input.`
  const incoming = edges.filter((e) => e.to === to).length
  if (tp.maxInputs >= 0 && incoming >= tp.maxInputs)
    return tp.maxInputs === 1
      ? `${target.name} already has its input.`
      : `${target.name} takes at most ${tp.maxInputs} inputs.`
  if (reaches(edges, to, from)) return 'That connection would create a loop.'
  return null
}

/** Structural warnings the canvas can show before the server is asked. */
export function nodeWarnings(node: PipelineNode, edges: PipelineEdge[]): string[] {
  const incoming = edges.filter((e) => e.to === node.id).length
  const out: string[] = []
  if (node.type === 'join' && incoming !== 2)
    out.push(`A join needs exactly 2 inputs; it has ${incoming}.`)
  if (node.type === 'condition') {
    const expr = typeof node.config.expression === 'string' ? node.config.expression : ''
    if (expr && !isConditionSupported(expr))
      out.push('The condition expression is not in the supported grammar.')
    if (edges.some((e) => e.from === node.id && e.condition === undefined))
      out.push('Every branch out of an If / Else needs to be marked true or false.')
  }
  return out
}

export type DatasetSchemaColumn = {
  name: string
  type?: { kind?: string; nullable?: boolean; precision?: number; scale?: number }
}
export type DatasetSchema = {
  contract?: string
  columns: DatasetSchemaColumn[]
  additional_columns?: string
}

function declaredSchema(node: PipelineNode | undefined): DatasetSchema | undefined {
  const schema = node?.config?.schema
  if (!schema || typeof schema !== 'object' || Array.isArray(schema)) return undefined
  const columns = (schema as { columns?: unknown }).columns
  if (
    !Array.isArray(columns) ||
    !columns.every(
      (column) =>
        column &&
        typeof column === 'object' &&
        typeof (column as { name?: unknown }).name === 'string',
    )
  )
    return undefined
  const names = columns.map((column) => (column as { name: string }).name)
  if (names.some((name) => !name.trim()) || new Set(names).size !== names.length) return undefined
  return { ...(schema as DatasetSchema), columns: columns as DatasetSchemaColumn[] }
}

/** Derives the declared output of a join for editor previews only. */
export function joinOutputSchema(
  left: DatasetSchema | undefined,
  right: DatasetSchema | undefined,
  config: Record<string, unknown>,
) {
  if (!left || !right) return { columns: undefined, error: undefined }
  const leftKey = typeof config.left_key === 'string' ? config.left_key : ''
  const rightKey =
    typeof config.right_key === 'string' && config.right_key ? config.right_key : leftKey
  if (!leftKey || !rightKey) return { columns: undefined, error: undefined }
  const leftNames = new Set(left.columns.map((column) => column.name))
  const rightNames = new Set(right.columns.map((column) => column.name))
  if (!leftNames.has(leftKey))
    return { columns: undefined, error: `Left key "${leftKey}" is not in the declared columns.` }
  if (!rightNames.has(rightKey))
    return { columns: undefined, error: `Right key "${rightKey}" is not in the declared columns.` }
  const leftType = left.columns.find((column) => column.name === leftKey)?.type?.kind
  const rightType = right.columns.find((column) => column.name === rightKey)?.type?.kind
  if (
    leftType &&
    rightType &&
    leftType !== rightType &&
    leftType !== 'unknown' &&
    rightType !== 'unknown'
  ) {
    return {
      columns: undefined,
      error: `Join keys "${leftKey}" and "${rightKey}" have incompatible types.`,
    }
  }

  const collisions = right.columns
    .filter(
      (column) => leftNames.has(column.name) && !(column.name === rightKey && leftKey === rightKey),
    )
    .map((column) => column.name)
  const policy =
    typeof config.collision_policy === 'string' && config.collision_policy
      ? config.collision_policy
      : 'prefix'
  if (policy === 'error' && collisions.length)
    return {
      columns: undefined,
      error: `Collision policy "error" rejects: ${collisions.join(', ')}.`,
    }
  if (!['error', 'prefix', 'alias'].includes(policy))
    return { columns: undefined, error: `Unknown collision policy "${policy}".` }
  const alias = typeof config.right_alias === 'string' ? config.right_alias.trim() : ''
  if (policy === 'alias' && !alias)
    return { columns: undefined, error: 'Alias collision policy requires a right-side alias.' }

  const columns = [...left.columns]
  const used = new Set(columns.map((column) => column.name))
  for (const column of right.columns) {
    if (column.name === rightKey && leftKey === rightKey) continue
    let name = column.name
    if (policy === 'alias') name = `${alias}_${name}`
    else if (policy === 'prefix' && collisions.length) {
      name = `right_${name}`
      while (used.has(name)) name = `right_${name}`
    }
    if (used.has(name))
      return { columns: undefined, error: `Join output cannot represent "${name}" uniquely.` }
    used.add(name)
    columns.push({ ...column, name })
  }
  return { columns }
}

/** Derives the conservative output of the editor's transform rules. */
export function transformOutputSchema(
  input: DatasetSchema | undefined,
  config: Record<string, unknown>,
) {
  if (!input) return undefined
  const rules = Array.isArray(config.rules) ? config.rules : []
  let columns: DatasetSchemaColumn[] = input.columns.map((column) => ({
    ...column,
    type: column.type ? { ...column.type } : undefined,
  }))
  for (const raw of rules) {
    if (!raw || typeof raw !== 'object') return undefined
    const rule = raw as Record<string, unknown>
    const rawType = typeof rule.type === 'string' ? rule.type : ''
    const type =
      (
        {
          rename: 'rename_columns',
          filter: 'filter_rows',
          drop: 'drop_columns',
          function: 'apply_function',
          replace: 'replace_values',
          dedup: 'deduplicate',
          agg: 'aggregate',
        } as Record<string, string>
      )[rawType] ?? rawType
    if (
      type === 'rename_columns' &&
      rule.mapping &&
      typeof rule.mapping === 'object' &&
      !Array.isArray(rule.mapping)
    ) {
      const mapping = rule.mapping as Record<string, unknown>
      const names = new Set<string>()
      columns = columns.map((column) => {
        const name =
          typeof mapping[column.name] === 'string' && mapping[column.name]
            ? (mapping[column.name] as string)
            : column.name
        if (names.has(name)) return { ...column, name: '' }
        names.add(name)
        return { ...column, name }
      })
      if (columns.some((column) => !column.name)) return undefined
    } else if (type === 'drop_columns' && Array.isArray(rule.columns)) {
      const drop = new Set(
        rule.columns.filter((column): column is string => typeof column === 'string'),
      )
      if ([...drop].some((name) => !columns.some((column) => column.name === name)))
        return undefined
      columns = columns.filter((column) => !drop.has(column.name))
    } else if (type === 'add_column') {
      const name = typeof rule.name === 'string' ? rule.name.trim() : ''
      if (!name || columns.some((column) => column.name === name)) return undefined
      columns.push({
        name,
        type: expressionType(typeof rule.expression === 'string' ? rule.expression : '', {
          ...input,
          columns,
        }),
      })
    } else if (type === 'apply_function' || type === 'replace_values') {
      if (typeof rule.column !== 'string' || !columns.some((column) => column.name === rule.column))
        return undefined
    } else if (type === 'sort' || type === 'deduplicate' || type === 'filter_rows') {
      continue
    } else if (type === 'aggregate') {
      const aggregateFields = rule.agg_fields ?? rule.aggregations
      if (!Array.isArray(rule.group_by) || !Array.isArray(aggregateFields)) return undefined
      const source = new Map(columns.map((column) => [column.name, column]))
      const grouped: DatasetSchemaColumn[] = rule.group_by
        .filter((name): name is string => typeof name === 'string')
        .map((name) => source.get(name))
        .filter((column) => Boolean(column)) as DatasetSchemaColumn[]
      if (grouped.length !== rule.group_by.length) return undefined
      const aggregates = aggregateFields.map((entry) => {
        if (!entry || typeof entry !== 'object') return undefined
        const field = entry as Record<string, unknown>
        const sourceColumn = typeof field.column === 'string' ? source.get(field.column) : undefined
        const fn = typeof field.function === 'string' ? field.function : ''
        const alias =
          typeof field.alias === 'string' && field.alias.trim()
            ? field.alias.trim()
            : `${fn}_${field.column as string}`
        if (!sourceColumn || ['count', 'sum', 'avg', 'min', 'max'].indexOf(fn) < 0) return undefined
        const outputType = fn === 'count' ? { kind: 'int64' } : { kind: 'float64' }
        return { name: alias, type: outputType }
      })
      const validAggregates = aggregates.filter(Boolean) as DatasetSchemaColumn[]
      if (
        validAggregates.length !== aggregates.length ||
        new Set([...grouped, ...validAggregates].map((column) => column.name)).size !==
          grouped.length + validAggregates.length
      )
        return undefined
      columns = [...grouped, ...validAggregates]
    } else if (type) {
      return undefined
    }
  }
  return { contract: input.contract, columns, additional_columns: input.additional_columns }
}

/** Resolves declared schemas through the subset of nodes the editor can describe. */
export function outputSchemaForNode(
  nodeId: string,
  nodes: PipelineNode[],
  edges: PipelineEdge[],
  seen = new Set<string>(),
): DatasetSchema | undefined {
  if (seen.has(nodeId)) return undefined
  const node = nodes.find((candidate) => candidate.id === nodeId)
  if (!node) return undefined
  const own = declaredSchema(node)
  if (own) return own
  if (['dataset_map', 'dataset_filter', 'condition', 'wait'].includes(node.type)) {
    const input = edges.find((edge) => edge.to === nodeId)
    return input
      ? outputSchemaForNode(input.from, nodes, edges, new Set(seen).add(nodeId))
      : undefined
  }
  if (node.type === 'union') {
    const inputs = edges.filter((edge) => edge.to === nodeId)
    const schemas = inputs.map((edge) =>
      outputSchemaForNode(edge.from, nodes, edges, new Set(seen).add(nodeId)),
    )
    if (schemas.length < 2 || schemas.some((schema) => !schema)) return undefined
    const first = schemas[0]!
    if (
      schemas.some(
        (schema) =>
          schema!.columns.length !== first.columns.length ||
          schema!.columns.some(
            (column, index) =>
              column.name !== first.columns[index].name ||
              column.type?.kind !== first.columns[index].type?.kind,
          ),
      )
    )
      return undefined
    return first
  }
  if (node.type !== 'join' && node.type !== 'transform') return undefined
  const inputs = edges.filter((edge) => edge.to === nodeId)
  if (node.type === 'transform') {
    if (inputs.length !== 1) return undefined
    return transformOutputSchema(
      outputSchemaForNode(inputs[0].from, nodes, edges, new Set(seen).add(nodeId)),
      node.config ?? {},
    )
  }
  if (inputs.length !== 2) return undefined
  const nextSeen = new Set(seen).add(nodeId)
  const left = outputSchemaForNode(inputs[0].from, nodes, edges, nextSeen)
  const right = outputSchemaForNode(inputs[1].from, nodes, edges, nextSeen)
  const result = joinOutputSchema(left, right, node.config ?? {})
  return result.columns ? { columns: result.columns } : undefined
}

/*
 * IR version. A conditional edge requires IR "2.1" exactly. "" and "2.0"
 * are upgraded. "2.2" cannot carry conditional edges at all, so saving
 * refuses with an explanation instead of silently downgrading the pipeline
 * (which the Svelte editor did, dropping 2.2 semantics).
 */
export function irVersionFor(
  pipeline: Pick<Pipeline, 'ir_version'>,
  edges: PipelineEdge[],
): { version?: string; error?: string } {
  const conditional = edges.some((e) => e.condition !== undefined)
  if (!conditional) return { version: pipeline.ir_version }
  if (!pipeline.ir_version || pipeline.ir_version === '2.0' || pipeline.ir_version === '2.1')
    return { version: '2.1' }
  return {
    error: `This pipeline uses IR ${pipeline.ir_version}, which does not support If / Else branches. Remove the branch labels or recreate the branch in an IR 2.1 pipeline.`,
  }
}

export function buildSavePayload(
  pipeline: Pipeline,
  nodes: PipelineNode[],
  edges: PipelineEdge[],
): Pipeline {
  const ir = irVersionFor(pipeline, edges)
  if (ir.error) throw new Error(ir.error)
  const payload: Pipeline = { ...pipeline, nodes, edges }
  if (ir.version === undefined) delete payload.ir_version
  else payload.ir_version = ir.version
  return payload
}

/*
 * Layered layout: each node goes one column right of its furthest
 * predecessor, rows are ordered by the average row of their predecessors to
 * reduce crossings, and columns are centred on each other. Nodes inside a
 * cycle (which the server rejects anyway) keep their position.
 */
export function autoLayout(nodes: PipelineNode[], edges: PipelineEdge[]): PipelineNode[] {
  const ids = new Set(nodes.map((n) => n.id))
  const valid = edges.filter((e) => ids.has(e.from) && ids.has(e.to))
  const indegree = new Map(nodes.map((n) => [n.id, 0]))
  const preds = new Map(nodes.map((n) => [n.id, [] as string[]]))
  const succ = new Map(nodes.map((n) => [n.id, [] as string[]]))
  for (const e of valid) {
    indegree.set(e.to, (indegree.get(e.to) ?? 0) + 1)
    preds.get(e.to)!.push(e.from)
    succ.get(e.from)!.push(e.to)
  }
  const layer = new Map<string, number>()
  const queue = nodes.filter((n) => !indegree.get(n.id)).map((n) => n.id)
  queue.forEach((id) => layer.set(id, 0))
  while (queue.length) {
    const id = queue.shift()!
    for (const next of succ.get(id)!) {
      layer.set(next, Math.max(layer.get(next) ?? 0, (layer.get(id) ?? 0) + 1))
      indegree.set(next, indegree.get(next)! - 1)
      if (indegree.get(next) === 0) queue.push(next)
    }
  }
  const columns: string[][] = []
  for (const n of nodes) {
    const l = layer.get(n.id)
    if (l === undefined) continue
    ;(columns[l] ??= []).push(n.id)
  }
  const row = new Map<string, number>()
  columns.forEach((col, c) => {
    if (c > 0) {
      const weight = (id: string) => {
        const ps = preds.get(id)!.filter((p) => row.has(p))
        return ps.length ? ps.reduce((s, p) => s + row.get(p)!, 0) / ps.length : Infinity
      }
      col.sort((a, b) => weight(a) - weight(b))
    }
    col.forEach((id, r) => row.set(id, r))
  })
  const tallest = Math.max(1, ...columns.map((c) => c?.length ?? 0))
  const gapX = NODE_WIDTH + 90
  const gapY = NODE_HEIGHT + 46
  return nodes.map((n) => {
    const l = layer.get(n.id)
    if (l === undefined) return n
    const offset = ((tallest - columns[l].length) * gapY) / 2
    return { ...n, position: { x: 60 + l * gapX, y: 60 + offset + row.get(n.id)! * gapY } }
  })
}

/**
 * The pipeline's nodes laid out when they are stacked: several nodes, all at
 * one position. A pipeline compiled from code (deployed from a repository,
 * say) carries no layout, so every node arrives at the origin and the
 * editor would draw them on top of each other. Laying them out here, as
 * part of loading, keeps that from counting as an edit.
 */
export function arrangeStacked(nodes: PipelineNode[], edges: PipelineEdge[]): PipelineNode[] {
  if (nodes.length < 2) return nodes
  const [first] = nodes
  const stacked = nodes.every(
    (n) => n.position?.x === first.position?.x && n.position?.y === first.position?.y,
  )
  return stacked ? autoLayout(nodes, edges) : nodes
}

/**
 * Where to put a node added by clicking the palette: the anchor (the centre
 * of the view) if it is free, otherwise the nearest free slot below and then
 * to the right of it. Without this, two clicks stacked two nodes exactly on
 * top of each other and the second hid the first.
 */
export function nextFreePosition(nodes: PipelineNode[], anchor?: { x: number; y: number }) {
  const start = anchor ?? { x: 80, y: 80 }
  const overlaps = (p: { x: number; y: number }) =>
    nodes.some(
      (n) =>
        Math.abs(n.position.x - p.x) < NODE_WIDTH + 20 &&
        Math.abs(n.position.y - p.y) < NODE_HEIGHT + 20,
    )
  const stepX = NODE_WIDTH + 90
  const stepY = NODE_HEIGHT + 46
  for (let i = 0; i < 200; i++) {
    const p = {
      x: Math.round(start.x + Math.floor(i / 5) * stepX),
      y: Math.round(start.y + (i % 5) * stepY),
    }
    if (!overlaps(p)) return p
  }
  return { x: Math.round(start.x), y: Math.round(start.y) }
}

/** Keys edited by the settings drawer; everything else on the pipeline passes through untouched. */
export function sanitizeTags(input: string[]) {
  return [...new Set(input.map((t) => t.trim()).filter(Boolean))]
}
