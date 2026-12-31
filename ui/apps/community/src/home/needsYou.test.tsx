// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { WorkspaceChange } from '@brokoli/api'

const api = vi.hoisted(() => ({ summaryPage: vi.fn(), workspaceChanges: vi.fn() }))
vi.mock('@brokoli/api', async (importOriginal) => {
  const real = await importOriginal<typeof import('@brokoli/api')>()
  return { ...real, pipelineApi: { ...real.pipelineApi, ...api } }
})
vi.mock('@brokoli/auth', () => ({ useSession: () => ({ status: 'authenticated' }) }))

import { HomePage } from './HomePage'
import { changesToReview, useNeedsYou } from './needsYou'

const c = (id: string, status: WorkspaceChange['status'], stale = false) =>
  ({ id, status, stale }) as WorkspaceChange

afterEach(cleanup)

const Badge = () => <output>{useNeedsYou().total}</output>

function mount(failed: number, total: number) {
  api.workspaceChanges.mockResolvedValue([])
  api.summaryPage.mockResolvedValue({
    items: Array.from({ length: failed }, (_, i) => ({ id: `p${i}`, name: `flow ${i}` })),
    total,
  })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <Badge />
        <HomePage />
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('Home', () => {
  it('counts all pipelines whose latest run failed, and lists the newest', async () => {
    mount(25, 142)
    expect(await screen.findByText('flow 24')).toBeTruthy()
    expect(screen.getByRole('status').textContent).toBe('142')
    expect(screen.getByText(/newest 25 of 142/)).toBeTruthy()
    expect(api.summaryPage.mock.calls.map(([query]) => query)).toEqual([
      { page: 1, page_size: 25, last_run: 'failing', sort: 'last_run' },
    ])
  })

  it('says nothing about others when it lists all of them', async () => {
    mount(2, 2)
    expect(await screen.findByText('flow 1')).toBeTruthy()
    expect(screen.queryByText(/newest/)).toBeNull()
  })
})

describe('changesToReview', () => {
  it('keeps open changes, the ones that can still be applied first', () => {
    expect(
      changesToReview([c('stale', 'open', true), c('done', 'applied'), c('fresh', 'open')]).map(
        (x) => x.id,
      ),
    ).toEqual(['fresh', 'stale'])
  })
})
