// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { pipelineApi, runApi, triggersApi, type LogEntry, type NodeRun, type Pipeline, type Run } from '@brokoli/api'
import { ToastProvider } from '@brokoli/ui'
import { RunsPage } from './RunsPage'

vi.mock('@brokoli/auth', () => ({ useSession: () => ({ can: () => true }) }))
vi.mock('@brokoli/pipeline-session', () => ({ PipelineGraph: () => null, stepLine: (n: { name: string }) => n.name }))

const at = (s: number) => new Date(Date.UTC(2027, 0, 2, 3, 0, s)).toISOString()
const nodes = ['read', 'convert', 'write'].map((id) => ({ id, name: `Step ${id}`, type: 'code', config: {}, position: { x: 0, y: 0 } }))
const pipeline = { id: 'p', name: 'Rates', schedule: '', enabled: true, nodes, edges: [] } as unknown as Pipeline
const node = (node_id: string, status: string, s: number, error = '') => ({ id: node_id, node_id, status, started_at: at(s), duration_ms: 5, row_count: 3, error }) as NodeRun
const failed = {
  id: 'run-failed', pipeline_id: 'p', status: 'failed', started_at: at(0), finished_at: at(9),
  node_runs: [node('read', 'success', 1), node('convert', 'failed', 2, "no rate for 'BR'\nTraceback: line 3")],
} as unknown as Run
const cancelled = { ...failed, id: 'run-cancelled', status: 'cancelled' } as Run
const good = { ...failed, id: 'run-good', status: 'success', node_runs: [node('read', 'success', 1)] } as Run

beforeEach(() => {
  const runs = [failed, cancelled, good]
  vi.spyOn(pipelineApi, 'get').mockResolvedValue(pipeline)
  vi.spyOn(pipelineApi, 'runsPage').mockResolvedValue({ items: runs, has_next: false } as never)
  vi.spyOn(pipelineApi, 'changes' as never).mockResolvedValue([] as never)
  vi.spyOn(runApi, 'get').mockImplementation(async (id) => runs.find((r) => r.id === id)!)
  vi.spyOn(runApi, 'events').mockResolvedValue([])
  vi.spyOn(runApi, 'logs').mockResolvedValue([
    { node_id: 'read', level: 'info', message: 'read 3 rows', timestamp: at(1) },
    { node_id: 'convert', level: 'error', message: 'no such rate', timestamp: at(2) },
  ] as LogEntry[])
  vi.spyOn(triggersApi, 'runNotices').mockResolvedValue([])
})
afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

function open(address: string) {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter initialEntries={[address]}>
        <ToastProvider>
          <RunsPage pipelineId="p" />
        </ToastProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

it('opens a failed run on the step that broke it, with the reason and its own log', async () => {
  open('/')
  const panel = await screen.findByRole('region', { name: 'Step Step convert' })
  expect(screen.getByText('Step convert failed')).toBeTruthy()
  expect(screen.getByText("no rate for 'BR'")).toBeTruthy()
  expect(screen.queryByText(/line 3/)).toBeNull()
  expect(await within(panel).findByText('no such rate')).toBeTruthy()
  expect(within(panel).queryByText('read 3 rows')).toBeNull()
  await userEvent.click(within(panel).getByRole('button', { name: 'Back to the whole run' }))
  expect(await screen.findByText('read 3 rows')).toBeTruthy()
})

it('does not call a cancelled run broken', async () => {
  open('/?run=run-cancelled')
  expect(await screen.findByRole('region', { name: 'The whole run' })).toBeTruthy()
  expect(screen.queryByText('Step convert failed')).toBeNull()
})

it('goes from run to run with the arrow keys', async () => {
  open('/?run=run-good')
  const chosen = await screen.findByRole('option', { selected: true })
  chosen.focus()
  await userEvent.keyboard('{ArrowRight}')
  expect(await screen.findByRole('heading', { name: /^Run .*ancelled/i })).toBeTruthy()
})

it('offers to try again when the log cannot be read', async () => {
  vi.mocked(runApi.logs).mockRejectedValueOnce(new Error('the database is away'))
  open('/?run=run-good')
  await userEvent.click(await screen.findByRole('button', { name: 'Try again' }))
  expect(await screen.findByText('read 3 rows')).toBeTruthy()
})
