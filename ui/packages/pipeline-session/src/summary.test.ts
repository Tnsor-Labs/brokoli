import { describe, expect, it } from 'vitest'
import type { PipelineNode } from '@brokoli/api'
import { stepLine, stepSummary } from './summary'

const step = (type: string, config: Record<string, unknown> = {}) =>
  ({ id: 'n', type, name: 'Step', config }) as PipelineNode

describe('what a step says on its card', () => {
  it.each([
    ['source_file', { path: '/data/in/orders.csv' }, 'orders.csv'],
    ['source_file', { path: 'in/orders.csv', conn_id: 'lake' }, 'orders.csv · lake'],
    [
      'source_db',
      { query: 'SELECT id, total\nFROM shop.orders WHERE id > 1', conn_id: 'shop' },
      'shop.orders · shop',
    ],
    ['source_db', { query: '-- all of them\nselect * from "Orders"' }, 'Orders'],
    [
      'source_db',
      { query: 'select a.id from a join b on a.id = b.id' },
      'select a.id from a join b on a.id = b.id',
    ],
    [
      'source_db',
      { query: 'with x as (select 1) select * from x' },
      'with x as (select 1) select * from x',
    ],
    [
      'source_api',
      { url: 'https://api.example.com/v1/orders', method: 'GET' },
      'api.example.com/v1/orders',
    ],
    ['source_api', { url: '/v1/orders', conn_id: 'crm', method: 'POST' }, 'POST · /v1/orders'],
    [
      'transform',
      { rules: [{ type: 'filter_rows' }, { type: 'sort' }, { type: 'filter_rows' }] },
      'filter, sort',
    ],
    ['code', { script: 'x = 1' }, 'Python'],
    ['code', { script: 'x', language: 'typescript' }, 'TypeScript'],
    ['join', { left_key: 'id', right_key: 'order_id', join_type: 'left' }, 'left · id = order_id'],
    ['join', { left_key: 'id' }, 'inner · on id'],
    ['quality_check', { rules: [{}, {}] }, '2 checks'],
    ['quality_check', { checks: [{}] }, '1 check'],
    [
      'sink_db',
      { table: 'marts.orders', mode: 'upsert', conn_id: 'wh' },
      'marts.orders · upsert · wh',
    ],
    ['condition', { expression: 'row_count  >\n0' }, 'row_count > 0'],
  ])('%s %j', (type, config, said) => expect(stepSummary(step(type, config))).toBe(said))

  it('does not show a password or a query of an address', () => {
    expect(
      stepSummary(
        step('source_api', { url: 'https://me:secret@api.example.com/x?key=secret#secret' }),
      ),
    ).toBe('api.example.com/x')
    expect(stepSummary(step('sink_api', { url: '/x?key=secret' }))).toBe('/x')
    expect(
      stepSummary(
        step('notify', {
          webhook_url: 'https://hooks.slack.com/services/T0/B0/secret',
          notify_type: 'slack',
        }),
      ),
    ).toBe('Slack · hooks.slack.com')
  })

  it('shows the type of a step that is not set up, and of one it does not know', () => {
    expect(stepLine(step('source_db'))).toBe('Database Source')
    expect(stepLine(step('made_by_plugin', { a: 1 }))).toBe('Made by plugin')
  })
})
