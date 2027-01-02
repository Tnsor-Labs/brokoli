import type { DatasetSchema, DatasetSchemaColumn } from './schema'

/*
 * What the editor can say about an add_column expression before it runs. The
 * engine's rules are in engine/text_expression.go, and docs/add-column.md
 * describes them: a computation over the columns gives a number, a condition
 * or text, and everything else is written as text.
 */

const FUNCTIONS: Record<string, 'float64' | 'int64' | 'string' | 'unknown'> = {
  abs: 'float64',
  ceil: 'float64',
  floor: 'float64',
  round: 'float64',
  length: 'int64',
  upper: 'string',
  lower: 'string',
  trim: 'string',
  concat: 'string',
  if: 'unknown',
  coalesce: 'unknown',
}
const KEYWORDS = new Set(['and', 'or', 'not', 'true', 'false', 'null'])
const QUOTED = /'[^']*'|"[^"]*"/g

/** The expression with every column name, function name and quoted string marked. */
function outline(expression: string, schema: DatasetSchema | undefined) {
  const columns = (schema?.columns ?? [])
    .map((column) => column.name)
    .sort((a, b) => b.length - a.length)
  let rest = expression.replace(QUOTED, '§')
  for (const name of columns) {
    const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    rest = rest.replace(new RegExp(`(?<![\\w.¤])${escaped}(?![\\w.(])`, 'g'), '¤')
  }
  const functions: string[] = []
  rest = rest.replace(/([A-Za-z]+)\s*\(/g, (call, name: string) => {
    if (!(name.toLowerCase() in FUNCTIONS)) return call
    functions.push(name.toLowerCase())
    return '('
  })
  const words = (rest.match(/[A-Za-z_][\w.]*/g) ?? []).filter(
    (word) => !KEYWORDS.has(word.toLowerCase()),
  )
  return { rest, functions, words }
}

/** Names in a computation that are neither a column nor a function the engine has. */
export function unknownNames(expression: string, schema: DatasetSchema | undefined) {
  if (!schema || !/[+*/%<>=()-]/.test(expression)) return []
  return [...new Set(outline(expression, schema).words)]
}

/** The type the engine gives the new column, or unknown when it depends on the rows. */
export function expressionType(
  expression: string,
  schema: DatasetSchema | undefined,
): DatasetSchemaColumn['type'] | undefined {
  const value = expression.trim()
  if (!value) return undefined
  const { rest, functions, words } = outline(value, schema)
  if (words.length) return { kind: schema ? 'string' : 'unknown' }
  if (!/[-+*/%<>=(]|\b(and|or|not)\b/i.test(rest)) return { kind: 'string' }
  if (/^[^(]*$/.test(rest) && !/[-*/%<>=]|\b(and|or|not)\b/i.test(rest)) return { kind: 'string' }
  if (functions.some((name) => FUNCTIONS[name] === 'unknown')) return { kind: 'unknown' }
  if (/[<>=]|\b(and|or|not)\b/i.test(rest)) return { kind: 'boolean' }
  if (
    rest.includes('§') ||
    functions.some((name) => FUNCTIONS[name] === 'string' && !functions.includes('length'))
  )
    return { kind: 'string' }
  if (/^\([^()]*\)$/.test(rest)) {
    if (functions.length === 1) return { kind: FUNCTIONS[functions[0]!]! }
    const only = schema?.columns.find((column) => `(${column.name})` === value.replace(/\s/g, ''))
    if (only) return only.type
  }
  return { kind: 'float64' }
}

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
