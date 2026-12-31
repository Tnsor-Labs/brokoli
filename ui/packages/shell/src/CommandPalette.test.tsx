// @vitest-environment jsdom
import { cleanup, configure, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { PipelineSummaryQuery } from '@brokoli/api'

const api = vi.hoisted(() => ({ summaryPage: vi.fn() }))
vi.mock('@brokoli/api', async (importOriginal) => {
  const real = await importOriginal<typeof import('@brokoli/api')>()
  return {
    ...real,
    pipelineApi: { ...real.pipelineApi, ...api },
    connectionApi: { ...real.connectionApi, list: async () => [] },
    variableApi: { ...real.variableApi, list: async () => [] },
  }
})
vi.mock('@brokoli/auth', () => ({ useSession: () => ({ can: () => true }) }))

import { CommandPalette } from './CommandPalette'

configure({ asyncUtilTimeout: 10_000 })
vi.setConfig({ testTimeout: 30_000 })
const names = Array.from({ length: 300 }, (_, i) => `flow ${i}`)

beforeEach(() => {
  Element.prototype.scrollIntoView = () => {}
  api.summaryPage.mockImplementation(async (query: PipelineSummaryQuery) => {
    const found = names.filter((name) => name.includes(query.q!))
    return {
      items: found.slice(0, query.page_size).map((name) => ({ id: name, name, enabled: true })),
      total: found.length,
    }
  })
})
afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

function open() {
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <MemoryRouter>
        <CommandPalette pages={[]} actions={[]} onClose={() => {}} />
      </MemoryRouter>
    </QueryClientProvider>,
  )
  return (value: string) => fireEvent.change(screen.getByRole('combobox'), { target: { value } })
}

describe('CommandPalette', () => {
  it('has the server look for pipelines once typing pauses', async () => {
    const type = open()
    expect(api.summaryPage).not.toHaveBeenCalled()
    for (const text of ['f', 'fl', 'flow']) type(text)
    expect(screen.queryByText(/Nothing matches/)).toBeNull()
    expect(await screen.findByText('292 more, type more to narrow')).toBeTruthy()
    expect(api.summaryPage.mock.calls.map(([query]) => query)).toEqual([
      { page: 1, page_size: 100, q: 'flow' },
    ])
    type('flow 299')
    await waitFor(() => expect(screen.getAllByRole('option')).toHaveLength(1))
    expect(screen.queryByText(/more, type/)).toBeNull()
  })

  it('says that nothing matches only when the server has answered', async () => {
    const type = open()
    type('flow 299')
    expect(await screen.findByRole('option')).toBeTruthy()
    type('nothing like it')
    expect(screen.getByText('Loading pipelines')).toBeTruthy()
    expect(await screen.findByText(/Nothing matches/)).toBeTruthy()
  })

  it('says when pipelines cannot be searched', async () => {
    api.summaryPage.mockRejectedValue(new Error('no answer'))
    open()('flow')
    expect(await screen.findByText(/Pipelines could not be searched/)).toBeTruthy()
  })
})
