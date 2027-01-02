// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { cleanup, render, renderHook, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ReactNode } from 'react'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { pipelineApi, runApi, type LogEntry, type NodePreview, type Pipeline, type Run } from '@brokoli/api'
import { ToastProvider } from '@brokoli/ui'
import { editorRuns } from './editorRuns'

vi.mock('@brokoli/auth', () => ({ useSession: () => ({ can: () => true }) }))

const pipeline = {
  id: 'p',
  name: 'Orders',
  nodes: ['orders', 'customers', 'join'].map((id) => ({ id, name: `Step ${id}`, type: 'code', config: {}, position: { x: 0, y: 0 } })),
  edges: [
    { from: 'orders', to: 'join' },
    { from: 'customers', to: 'join' },
  ],
} as unknown as Pipeline
const node = (node_id: string, status: string, row_count = 0, error = '') => ({ id: node_id, node_id, status, row_count, duration_ms: 20, error })
const run = (id: string, status: string, node_runs: unknown[]) => ({ id, pipeline_id: 'p', status, started_at: '2027-01-02T03:00:00Z', node_runs }) as unknown as Run
const ended = run('run-ended', 'success', [node('orders', 'success', 5), node('customers', 'success', 2), node('join', 'success', 5)])
const running = run('run-running', 'running', [node('orders', 'success', 5), node('join', 'running')])
const failed = run('run-failed', 'failed', [node('orders', 'success', 5), node('join', 'failed', 0, 'no such column\nTraceback')])
const runs = [running, ended, failed]

beforeEach(() => {
  vi.spyOn(pipelineApi, 'runsPage').mockResolvedValue({ items: runs, has_next: false } as never)
  vi.spyOn(runApi, 'get').mockImplementation(async (id) => runs.find((r) => r.id === id)!)
  vi.spyOn(runApi, 'logs').mockResolvedValue([] as LogEntry[])
  vi.spyOn(runApi, 'preview').mockImplementation(async (_, id) => ({ columns: ['made_by'], rows: [{ made_by: `rows of ${id}` }] }) as unknown as NodePreview)
})
afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

const Around = ({ children }: { children: ReactNode }) => (
  <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
    <MemoryRouter>
      <ToastProvider>{children}</ToastProvider>
    </MemoryRouter>
  </QueryClientProvider>
)

it('shows the data of the last run that has ended', async () => {
  render(<editorRuns.StepData pipeline={pipeline} runId={null} step="join" side="output" />, { wrapper: Around })
  expect(await screen.findByText('rows of join')).toBeTruthy()
  expect(runApi.preview).toHaveBeenCalledWith('run-ended', 'join')
})

it('shows what each step before it gave', async () => {
  render(<editorRuns.StepData pipeline={pipeline} runId={null} step="join" side="input" />, { wrapper: Around })
  expect(await screen.findByText('rows of orders')).toBeTruthy()
  await userEvent.click(screen.getByRole('radio', { name: 'Step customers' }))
  expect(await screen.findByText('rows of customers')).toBeTruthy()
})

it('waits for a step of the shown run, and does not take the data of another', async () => {
  render(<editorRuns.StepData pipeline={pipeline} runId="run-running" step="join" side="output" />, { wrapper: Around })
  expect(await screen.findByText('Not there yet')).toBeTruthy()
  expect(runApi.preview).not.toHaveBeenCalled()
})

it('says that there is nothing before the first run', async () => {
  vi.mocked(pipelineApi.runsPage).mockResolvedValue({ items: [], has_next: false } as never)
  render(<editorRuns.StepData pipeline={pipeline} runId={null} step="join" side="output" />, { wrapper: Around })
  expect(await screen.findByText('No data yet')).toBeTruthy()
})

it('leads from the reason of a failure to its step', async () => {
  const onStep = vi.fn()
  render(<editorRuns.Panel pipeline={pipeline} runId="run-failed" step={null} onStep={onStep} onClose={() => {}} />, { wrapper: Around })
  expect((await screen.findByRole('alert')).textContent).toBe('Step join failed: no such column')
  await userEvent.click(screen.getByRole('button', { name: 'Step join' }))
  expect(onStep).toHaveBeenCalledWith('join')
})

it('gives the cards a state for each step and a line for those that ended', async () => {
  const shown = renderHook(() => editorRuns.useRun('p', 'run-running'), { wrapper: Around })
  await waitFor(() => expect(shown.result.current).not.toBeNull())
  expect(shown.result.current).toEqual({ statuses: { orders: 'success', join: 'running' }, lines: { orders: '5 rows, 20ms' } })
})
