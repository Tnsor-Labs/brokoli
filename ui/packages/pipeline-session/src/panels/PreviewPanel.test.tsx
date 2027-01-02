// @vitest-environment jsdom
import { afterEach, expect, it } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { DryRunResponse, PipelineNode } from '@brokoli/api'
import { PreviewPanel } from './PreviewPanel'

afterEach(cleanup)

const nodes = [
  ['write', 400],
  ['read', 0],
  ['change', 200],
].map(([id, x]) => ({ id, name: `Step ${id}`, type: 'code', config: {}, position: { x, y: 0 } })) as unknown as PipelineNode[]
const made = (id: string) => ({ node_id: id, status: 'success', columns: ['v'], rows: [{ v: `of ${id}` }] })
const result = {
  results: { write: { node_id: 'write', status: 'held', reason: 'It writes', rows: [] }, change: made('change'), read: made('read') },
} as unknown as DryRunResponse
const panel = (step: string | null) => <PreviewPanel result={result} nodes={nodes} step={step} onClose={() => {}} />
const active = () => screen.getByRole('tab', { selected: true }).textContent

it('lists the steps as they lie on the canvas and opens the last one with rows', () => {
  render(panel(null))
  expect(screen.getAllByRole('tab').map((t) => t.querySelector('span')!.textContent)).toEqual(['Step read', 'Step change', 'Step write'])
  expect(active()).toMatch(/^Step change/)
})

it('follows the step that is chosen on the canvas, and lets another be read', async () => {
  const { rerender } = render(panel('read'))
  expect(screen.getByText('of read')).toBeTruthy()
  await userEvent.click(screen.getByRole('tab', { name: /^Step change/ }))
  expect(screen.getByText('of change')).toBeTruthy()
  rerender(panel('write'))
  expect(screen.getByText('It writes.')).toBeTruthy()
})
