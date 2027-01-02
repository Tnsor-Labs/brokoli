/*
 * The few words that fit on the card of a step. They are read from the settings
 * the step has and only say what those say: a step that is not set up yet says
 * nothing, and its card shows its type.
 */

type Config = Record<string, unknown>

export const trimmed = (value: unknown) => (typeof value === 'string' ? value.trim() : '')
export const line = (value: unknown) => trimmed(value).replace(/\s+/g, ' ')
export const dots = (...parts: string[]) => parts.filter(Boolean).join(' · ')
export const counted = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`

/** The name of a file, not the folders before it. */
export const file = (path: unknown) => trimmed(path).replace(/\/+$/, '').split('/').pop() ?? ''

/** Where a request goes. A query or a password in the address is not shown: a card is for everybody to see. */
export function address(url: unknown, host = false): string {
  const text = trimmed(url)
  const [, server = '', path = ''] = /^[a-z][a-z0-9+.-]*:\/\/(?:[^/?#]*@)?([^/?#]*)([^?#]*)/i.exec(
    text,
  ) ?? ['', '', text.split(/[?#]/)[0]]
  return host ? server : `${server}${path === '/' && server ? '' : path}`
}

/** The table a plain query reads, or the start of the query. */
export function query(sql: unknown): string {
  const text = line(
    trimmed(sql)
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

export function rules(config: Config): string {
  const list = Array.isArray(config.rules) ? (config.rules as Config[]) : []
  const names = [
    ...new Set(list.map((r) => RULES[trimmed(r?.type)] ?? trimmed(r?.type).replaceAll('_', ' '))),
  ]
  return names.filter(Boolean).join(', ')
}

export const checks = (config: Config) => {
  const list = [config.rules, config.checks].find(Array.isArray)
  return list?.length ? counted(list.length, 'check') : ''
}
