import type { PipelineNode } from '@brokoli/api'
import { catalogEntry } from './catalog'

/*
 * What a step does, in the few words that fit on its card. It is read from
 * the settings the step has, and only says what they say: a step that is not
 * set up yet has no summary, and the card shows the step's type.
 */

type Config = Record<string, unknown>

const str = (value: unknown) => (typeof value === 'string' ? value.trim() : '')
const line = (value: unknown) => str(value).replace(/\s+/g, ' ')
const join = (...parts: string[]) => parts.filter(Boolean).join(' · ')
const counted = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`

/** The name of a file, not the folders before it. */
const file = (path: unknown) => str(path).replace(/\/+$/, '').split('/').pop() ?? ''

/** Where a request goes. A query or a password in the address is not shown: a card is for everybody to see. */
export function address(url: unknown, host = false): string {
  const text = str(url)
  const [, server = '', path = ''] = /^[a-z][a-z0-9+.-]*:\/\/(?:[^/?#]*@)?([^/?#]*)([^?#]*)/i.exec(
    text,
  ) ?? ['', '', text.split(/[?#]/)[0]]
  return host ? server : `${server}${path === '/' && server ? '' : path}`
}

/** The table a plain query reads, or the start of the query. */
export function query(sql: unknown): string {
  const text = line(
    str(sql)
      .replace(/--[^\n]*/g, ' ')
      .replace(/\/\*[\s\S]*?\*\//g, ' '),
  )
  const from = /^select\b.*?\bfrom\s+([\w."`[\]${}-]+)/i.exec(text)
  if (!from || /\bjoin\b|\bunion\b|\bfrom\s+\S+\s*,/i.test(text)) return text
  return from[1].replace(/["`[\]]/g, '')
}

const RULES: Record<string, string> = {
  rename_columns: 'rename',
  filter_rows: 'filter',
  drop_columns: 'drop columns',
  apply_function: 'change values',
  add_column: 'add column',
  replace_values: 'replace values',
  sort: 'sort',
  deduplicate: 'remove duplicates',
  aggregate: 'aggregate',
}

function rules(config: Config): string {
  const list = Array.isArray(config.rules) ? (config.rules as Config[]) : []
  const names = [
    ...new Set(list.map((r) => RULES[str(r?.type)] ?? str(r?.type).replaceAll('_', ' '))),
  ]
  return names.filter(Boolean).join(', ')
}

const checks = (config: Config) => {
  const list = [config.rules, config.checks].find(Array.isArray)
  return list?.length ? counted(list.length, 'check') : ''
}

const SUMMARY: Record<string, (config: Config, node: PipelineNode) => string> = {
  source_file: (c) => join(file(c.path), str(c.conn_id)),
  source_api: (c) => join(str(c.method).replace(/^get$/i, ''), address(c.url) || str(c.conn_id)),
  source_db: (c) => join(query(c.query), str(c.conn_id)),
  transform: rules,
  code: (c) =>
    str(c.script) || c.task_bundle
      ? ({ typescript: 'TypeScript', javascript: 'JavaScript' }[str(c.language)] ?? 'Python')
      : '',
  join: (c) => {
    const [left, right] = [str(c.left_key), str(c.right_key)]
    if (!left) return ''
    return join(
      str(c.join_type) || 'inner',
      right && right !== left ? `${left} = ${right}` : `on ${left}`,
    )
  },
  quality_check: checks,
  sql_generate: (c) => join(str(c.table), str(c.dialect)),
  sink_file: (c) => join(file(c.path), str(c.conn_id)),
  sink_db: (c) => join(str(c.table), str(c.mode).replace(/^append$/, ''), str(c.conn_id)),
  sink_api: (c) => join(str(c.method), address(c.url) || str(c.conn_id)),
  dbt: (c) => join(line(c.command), line(c.select)),
  notify: (c) =>
    str(c.webhook_url)
      ? join(str(c.notify_type) === 'slack' ? 'Slack' : 'Webhook', address(c.webhook_url, true))
      : '',
  bash: (c) => line(c.command),
  migrate: (c) => join(query(c.source_query), str(c.dest_table)),
  condition: (c) => line(c.expression),
}

/** In one line, what a step does; '' when its settings do not say. */
export function stepSummary(node: PipelineNode): string {
  return SUMMARY[node.type]?.(node.config ?? {}, node) ?? ''
}

/** The second line of a card: what the step does or, until it is set up, its type. */
export const stepLine = (node: PipelineNode) => stepSummary(node) || catalogEntry(node.type).label
