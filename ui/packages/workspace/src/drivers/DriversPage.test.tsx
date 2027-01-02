// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, expect, it, vi } from 'vitest'
import type { DriverCatalog } from '@brokoli/api'
import { ToastProvider } from '@brokoli/ui'

const api = vi.hoisted(() => ({ catalog: vi.fn() }))
vi.mock('@brokoli/api', async (importOriginal) => {
  const real = await importOriginal<typeof import('@brokoli/api')>()
  return { ...real, driverApi: { ...real.driverApi, catalog: api.catalog } }
})
vi.mock('@brokoli/auth', () => ({ useSession: () => ({ can: () => true }) }))

import { DriversPage } from './DriversPage'

afterEach(cleanup)

const driver = {
  name: 'sqlite',
  version: '1.0.0',
  installed: true,
  available: true,
  usable_by: ['sqlite'],
}

function open(catalog: Partial<DriverCatalog>) {
  api.catalog.mockResolvedValue({
    configured: true,
    native_worker_enabled: true,
    version: 1,
    platform: { os: 'linux', arch: 'amd64' },
    drivers: [],
    ...catalog,
  })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ToastProvider>
        <DriversPage />
      </ToastProvider>
    </QueryClientProvider>,
  )
}

it('says how to get drivers when there is no catalog, and nothing about what a catalog has', async () => {
  open({ configured: false })
  expect(await screen.findByText('No drivers installed')).toBeTruthy()
  expect(screen.getAllByText('BROKOLI_DRIVER_INDEX')).toHaveLength(1)
  expect(screen.queryByText(/catalog has none/)).toBeNull()
  expect(screen.queryByText('Curated catalog')).toBeNull()
})

it('lists what is installed without a catalog', async () => {
  open({ configured: false, drivers: [driver] as DriverCatalog['drivers'] })
  expect(await screen.findByText('Installed drivers')).toBeTruthy()
  expect(screen.getByText('No driver catalog configured')).toBeTruthy()
  expect(screen.queryByText('No drivers installed')).toBeNull()
})

it('names the platform that the catalog has nothing for', async () => {
  open({})
  expect(await screen.findByText(/has none for linux\/amd64/)).toBeTruthy()
  expect(screen.queryByText('BROKOLI_DRIVER_INDEX')).toBeNull()
})

it('asks nobody to set a catalog where the platform provides the drivers', async () => {
  open({ configured: false, managed: true })
  expect(await screen.findByText('No drivers provided')).toBeTruthy()
  expect(screen.queryByText('BROKOLI_DRIVER_INDEX')).toBeNull()
})
