import type { PipelineEdge, PipelineNode } from '@brokoli/api'
import { expressionType } from './expression'

/* The columns a step gives the next one, as far as the editor can tell. */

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
