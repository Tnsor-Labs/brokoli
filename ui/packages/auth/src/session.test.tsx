// @vitest-environment jsdom
import { act, cleanup, render, screen } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'

const api = vi.hoisted(() => ({ me: vi.fn() }))
vi.mock('@brokoli/api', async (importOriginal) => {
  const real = await importOriginal<typeof import('@brokoli/api')>()
  return {
    ...real,
    resolveWorkspace: async () => [],
    authApi: { ...real.authApi, setup: async () => ({ needs_setup: false }), me: api.me, permissions: async () => ['runs.cancel'] },
  }
})

import { SessionProvider, useSession } from './session'

afterEach(cleanup)

it('shows an edited name without a new sign-in', async () => {
  let refresh = async () => {}
  function Who() {
    const session = useSession()
    refresh = session.refreshUser
    return <p>{`${session.status} ${session.user?.display_name} ${session.can('runs.cancel')}`}</p>
  }
  api.me.mockResolvedValue({ id: 'u', username: 'ada', role: 'admin', display_name: 'Ada' })
  render(<SessionProvider><Who /></SessionProvider>)
  await screen.findByText('authenticated Ada true')
  api.me.mockResolvedValue({ id: 'u', username: 'ada', role: 'admin', display_name: 'Ada Lovelace' })
  await act(refresh)
  await screen.findByText('authenticated Ada Lovelace true')
})
