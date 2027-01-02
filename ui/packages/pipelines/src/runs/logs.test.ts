import { expect, it } from 'vitest'
import type { LogEntry } from '@brokoli/api'
import { BLOCK, blocks, filterLines, matches, rowsOf } from './logs'

const line = (node_id: string, level: string, message: string) =>
  ({ node_id, level, message }) as LogEntry
const log = [
  line('a', 'info', 'Read 5 rows'),
  line('b', 'warning', 'Slow'),
  line('b', 'error', 'No rate for BR\nKeyError'),
]

it('filters by step, level and text together', () => {
  const by = { step: null, level: 'all', search: '' }
  expect(filterLines(log, by)).toHaveLength(3)
  expect(filterLines(log, { ...by, step: 'b' })).toHaveLength(2)
  expect(filterLines(log, { ...by, level: 'warning' })).toHaveLength(2)
  expect(filterLines(log, { ...by, step: 'b', search: ' keyERROR ' })).toEqual([log[2]])
})

it('marks each match and loses no text', () => {
  expect(matches('rate of the rate', 'RATE')).toEqual(['', 'rate', ' of the ', 'rate', ''])
  expect(matches('nothing', 'rate')).toEqual(['nothing'])
  expect(matches('İstanbul rate', 'rate').join('')).toBe('İstanbul rate')
})

it('cuts the log in blocks and knows their height', () => {
  const many = Array.from({ length: BLOCK + 1 }, (_, i) => line('a', 'info', String(i)))
  expect(blocks(many).map((b) => b.length)).toEqual([BLOCK, 1])
  expect(blocks(many).flat()).toEqual(many)
  expect(rowsOf(log)).toBe(4)
})
