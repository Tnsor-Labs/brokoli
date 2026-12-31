// @vitest-environment jsdom
import { cleanup, configure, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { PipelineSummaryQuery } from '@brokoli/api'
import { ToastProvider } from '@brokoli/ui'

const api = vi.hoisted(() => ({ summaryPage: vi.fn(), get: vi.fn(), update: vi.fn() }))
vi.mock('@brokoli/api', async (importOriginal) => {
  const real = await importOriginal<typeof import('@brokoli/api')>()
  return {
    ...real,
    pipelineApi: { ...real.pipelineApi, ...api },
    schedulerApi: { ...real.schedulerApi, status: async () => [] },
  }
})
vi.mock('@brokoli/auth', () => ({ useSession: () => ({ can: () => true }) }))
vi.mock('../live', () => ({ useNow: () => Date.now(), useRunActivity: () => {} }))

import { PipelinesPage } from './PipelinesPage'

// Rows take jsdom a while on a busy machine.
configure({ asyncUtilTimeout: 10_000 })
vi.setConfig({ testTimeout: 30_000 })

const names = Array.from({ length: 60 }, (_, i) => `flow ${String(i + 1).padStart(2, '0')}`)
let left = names

/** Does what the server does, with the name alone. */
function serve(query: PipelineSummaryQuery) {
  const found = left.filter((name) => name.includes(query.q ?? ''))
  const size = query.page_size ?? 25
  return Promise.resolve({
    items: found.slice((query.page - 1) * size, query.page * size).map((name) => ({
      id: name,
      name,
      description: '',
      enabled: true,
      tags: [],
      run_history: null,
      last_run_status: 'success',
    })),
    total: found.length,
    page: query.page,
    page_size: size,
    pages: Math.ceil(found.length / size),
    health: { healthy: left.length - 10, paused: 7, '': 3 },
    tags: ['daily'],
  })
}

const asked = () => api.summaryPage.mock.calls.map(([query]) => query as PipelineSummaryQuery)
// Not by role: to work out the roles of 25 rows takes jsdom longer than everything else here.
const shown = () => [...document.querySelectorAll('.bk-pl-title')].map((a) => a.textContent)
const next = () => fireEvent.click(screen.getByLabelText('Next page'))
const scope = (name: string) => screen.getByText(name).closest('[role=radio]')!

function mount() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <MemoryRouter>
          <PipelinesPage />
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  )
  return qc
}

beforeEach(() => {
  left = names
  localStorage.clear()
  api.summaryPage.mockImplementation(serve)
})
afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

describe('PipelinesPage', () => {
  it('asks for one page at a time, with the counts of all pipelines', async () => {
    mount()
    await screen.findByText('flow 25')
    expect(shown()).toHaveLength(25)
    expect(scope('All').textContent).toBe('All60')
    expect(scope('Paused').textContent).toBe('Paused7')
    next()
    await screen.findByText('flow 26')
    expect(asked().map((q) => q.page)).toEqual([1, 2])
  })

  it('sends the search once typing pauses, from the first page', async () => {
    mount()
    await screen.findByText('flow 01')
    next()
    await screen.findByText('flow 26')
    const box = screen.getByPlaceholderText(/search by name/i)
    for (const typed of ['f', 'fl', 'flow 4']) fireEvent.change(box, { target: { value: typed } })
    await waitFor(() => expect(shown()).toHaveLength(10))
    expect(asked().filter((q) => q.q)).toMatchObject([{ q: 'flow 4', page: 1 }])
  })

  it('sends the filters and the order', async () => {
    mount()
    await screen.findByText('flow 01')
    fireEvent.click(scope('Failing'))
    fireEvent.change(screen.getByLabelText('Filter by tag'), { target: { value: 'daily' } })
    fireEvent.change(screen.getByLabelText('Sort pipelines'), { target: { value: 'last_run' } })
    await waitFor(() =>
      expect(asked().at(-1)).toMatchObject({ health: 'failing', tag: 'daily', sort: 'last_run' }),
    )
  })

  it('goes to the last page when the one shown is gone', async () => {
    const qc = mount()
    await screen.findByText('flow 01')
    for (const first of ['flow 26', 'flow 51']) {
      next()
      await screen.findByText(first)
    }
    left = names.slice(0, 50)
    void qc.invalidateQueries()
    await screen.findByText('flow 26')
    expect(shown()).toHaveLength(25)
  })

  it('shows a paused pipeline as paused at once', async () => {
    mount()
    await screen.findByText('flow 01')
    api.get.mockResolvedValue({ id: 'flow 01', enabled: true })
    api.update.mockResolvedValue({ id: 'flow 01', enabled: false })
    api.summaryPage.mockReturnValue(new Promise(() => {}))
    fireEvent.click(screen.getByLabelText('Pause flow 01'))
    await screen.findByLabelText('Enable flow 01')
    expect(shown()).toHaveLength(25)
  })

  it('takes the "/" key before the shell, which was there first', async () => {
    let taken = false
    const shell = (e: KeyboardEvent) => (taken = e.defaultPrevented)
    window.addEventListener('keydown', shell)
    mount()
    await screen.findByText('flow 01')
    fireEvent.keyDown(document.body, { key: '/' })
    window.removeEventListener('keydown', shell)
    expect(taken).toBe(true)
    expect(document.activeElement).toBe(screen.getByPlaceholderText(/search by name/i))
  })
})
