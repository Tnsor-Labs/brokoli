// @vitest-environment jsdom
import { cleanup, configure, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { PipelineSummaryQuery } from '@brokoli/api'
import { ToastProvider } from '@brokoli/ui'

const api = vi.hoisted(() => ({ summaryPage: vi.fn(), upcoming: vi.fn() }))
vi.mock('@brokoli/api', async (importOriginal) => {
  const real = await importOriginal<typeof import('@brokoli/api')>()
  return {
    ...real,
    pipelineApi: { ...real.pipelineApi, summaryPage: api.summaryPage },
    schedulerApi: { ...real.schedulerApi, upcoming: api.upcoming },
    observeApi: {
      ...real.observeApi,
      dashboard: async () => ({
        recent_runs: [],
        pipeline_rollups: [],
        top_failing: [],
        trends: [],
      }),
      calendar: async () => [],
      deadLetters: async () => [],
    },
  }
})
vi.mock('@brokoli/auth', () => ({ useSession: () => ({ can: () => true }) }))
vi.mock('@brokoli/pipelines', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@brokoli/pipelines')>()),
  useLiveConnected: () => true,
  useThrottledActivity: () => {},
}))

import { DashboardPage } from './DashboardPage'

configure({ asyncUtilTimeout: 10_000 })
vi.setConfig({ testTimeout: 30_000 })

function serve(count: number, failing: number) {
  api.upcoming.mockResolvedValue([
    { pipeline_id: 'a', pipeline_name: 'at noon', next_run: '2100-01-01T12:00:00Z' },
    { pipeline_id: 'b', pipeline_name: 'on no day', next_run: '0001-01-01T00:00:00Z' },
  ])
  api.summaryPage.mockImplementation(async (query: PipelineSummaryQuery) => {
    const names = Array.from(
      { length: query.last_run ? failing : count },
      (_, i) => `${query.last_run ? 'broken' : 'flow'} ${i}`,
    )
    const found = names.filter((name) => name.includes(query.q ?? ''))
    const size = query.page_size!
    return {
      items: found.slice((query.page - 1) * size, query.page * size).map((name) => ({
        id: name,
        name,
        enabled: true,
        last_run_status: 'failed',
        runs_success: 3,
        runs_failed: 1,
        last_day: { total: 2, success: 1, failed: 1, running: 0 },
      })),
      total: found.length,
      pages: Math.ceil(found.length / size),
      health: count ? { failing, healthy: count - failing } : {},
      enabled: count - 5,
      drafts: 2,
    }
  })
}

function mount() {
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <ToastProvider>
        <MemoryRouter>
          <DashboardPage />
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  )
}

afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

describe('DashboardPage', () => {
  it('shows the counts of all pipelines with two small requests', async () => {
    serve(4000, 130)
    mount()
    expect(await screen.findByText('flow 9')).toBeTruthy()
    expect(screen.getByText('3995 enabled, 3 paused, 2 drafts')).toBeTruthy()
    expect(screen.getByText('4000 in total')).toBeTruthy()
    expect(screen.getByText(/newest 25 of 130/)).toBeTruthy()
    expect(screen.getByText('130')).toBeTruthy()
    expect(screen.getAllByText('75%')).toHaveLength(10)
    expect(screen.getByText('at noon')).toBeTruthy()
    expect(screen.queryByText('on no day')).toBeNull()
    expect(api.upcoming).toHaveBeenCalledWith(6)
    expect(api.summaryPage.mock.calls.map(([query]) => query)).toEqual([
      { page: 1, page_size: 25, last_run: 'failing', sort: 'last_run' },
      { page: 1, page_size: 10, q: '', sort: 'attention' },
    ])
  })

  it('does not say that there are no pipelines when it cannot know', async () => {
    serve(4000, 130)
    api.summaryPage.mockRejectedValue(new Error('the database did not answer'))
    mount()
    expect(await screen.findByText('Pipelines could not be loaded')).toBeTruthy()
    const tile = screen.getByText('Pipelines', { selector: '.ob-stat-label' }).closest('.ob-stat')!
    expect(tile.textContent).toBe('Pipelines-')
  })

  it('goes through the pipelines and finds one', async () => {
    serve(40, 0)
    mount()
    await screen.findByText('flow 9')
    fireEvent.click(screen.getByLabelText('Next page'))
    await screen.findByText('flow 19')
    fireEvent.change(screen.getByPlaceholderText(/find a pipeline/i), {
      target: { value: 'flow 1' },
    })
    await waitFor(() => expect(screen.queryByText('flow 2')).toBeNull())
    expect(await screen.findByText('flow 11')).toBeTruthy()
    expect(api.summaryPage.mock.calls.map(([query]) => query).filter((query) => query.q)).toEqual([
      { page: 1, page_size: 10, q: 'flow 1', sort: 'attention' },
    ])
  })

  it('welcomes someone without pipelines', async () => {
    serve(0, 0)
    mount()
    expect(await screen.findByText('Nothing has run yet')).toBeTruthy()
  })
})
