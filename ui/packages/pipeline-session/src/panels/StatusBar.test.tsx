// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, renderHook, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { pipelineApi, type PipelineNode } from '@brokoli/api'
import { useChecks, type CheckState, type Issue } from '../editor/useChecks'
import type { Doc } from '../editor/useDocument'
import { StatusBar } from './StatusBar'

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

const nodes = [{ id: 'a', name: 'Read', type: 'source_file', config: { path: 'x.csv' }, position: { x: 0, y: 0 } }] as unknown as PipelineNode[]
const bar = (checkState: CheckState, issues = new Map<string, Issue>(), onCheckAgain = () => {}) => (
  <StatusBar nodes={nodes} connections={0} issues={issues} checkState={checkState} onCheckAgain={onCheckAgain} readonly={false} onSelect={() => {}} />
)

it('says that all is well only after the server has answered', async () => {
  const again = vi.fn()
  const { rerender } = render(bar('checking'))
  expect(screen.queryByText('No problems found')).toBeNull()
  expect(screen.getByText('Checking the steps')).toBeTruthy()
  rerender(bar('failed', undefined, again))
  expect(screen.queryByText('No problems found')).toBeNull()
  await userEvent.click(screen.getByRole('button', { name: /could not check the steps/ }))
  expect(again).toHaveBeenCalledOnce()
  rerender(bar('done'))
  expect(screen.getByText('No problems found')).toBeTruthy()
})

it('keeps the problems the editor sees by itself when the server does not answer', () => {
  render(bar('failed', new Map([['a', { level: 'error', errors: ['Path is missing'], warnings: [] }]])))
  expect(screen.getByText('1 step will not run')).toBeTruthy()
  expect(screen.getByRole('button', { name: /could not check the steps/ })).toBeTruthy()
})

it('tells a failed check from a good one, and checks again when asked', async () => {
  const ask = vi.spyOn(pipelineApi, 'checkNodes').mockRejectedValueOnce(new Error('405')).mockResolvedValue([])
  const doc = { pipeline: {}, nodes, edges: [] } as unknown as Doc
  const none = new Set<string>()
  const { result } = renderHook(() => useChecks(doc, none))
  expect(result.current.state).toBe('checking')
  await waitFor(() => expect(result.current.state).toBe('failed'), { timeout: 3000 })
  result.current.again()
  await waitFor(() => expect(result.current.state).toBe('done'), { timeout: 3000 })
  expect(ask).toHaveBeenCalledTimes(2)
})
