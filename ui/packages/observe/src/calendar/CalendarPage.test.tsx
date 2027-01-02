// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'

const today = new Date().toISOString().slice(0, 10)
vi.mock('@brokoli/api', async (importOriginal) => {
  const real = await importOriginal<typeof import('@brokoli/api')>()
  return { ...real, observeApi: { ...real.observeApi, calendar: async () => [{ date: today, total: 3, success: 2, failed: 1, running: 0 }] } }
})
vi.mock('@brokoli/pipelines', () => ({ useNow: () => Date.now(), useThrottledActivity: () => {} }))

import { CalendarPage } from './CalendarPage'

afterEach(cleanup)

it('goes from day to day without the squares of the grid', async () => {
  const { container } = render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <CalendarPage />
      </MemoryRouter>
    </QueryClientProvider>,
  )
  const next = await screen.findByLabelText('Next day')
  const day = () => container.querySelector('h2')?.textContent
  const newest = day()
  expect(next).toHaveProperty('disabled', true) // today is the last day

  fireEvent.click(screen.getByLabelText('Previous day'))
  expect(day()).not.toBe(newest)
  expect(screen.getByText('No runs started on this day.')).toBeTruthy()

  fireEvent.click(screen.getByLabelText('Next day'))
  expect(day()).toBe(newest)
})
