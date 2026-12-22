// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { authApi } from '@brokoli/api'
import { LoginPage } from './LoginPage'

const session = vi.hoisted(() => ({ status: 'anonymous' }))

vi.mock('./session', async (original) => ({
  ...(await original<typeof import('./session')>()),
  useSession: () => session,
}))

const open = (status: string, methods: Awaited<ReturnType<typeof authApi.methods>>) => {
  session.status = status
  vi.spyOn(authApi, 'methods').mockResolvedValue(methods)
  return render(
    <MemoryRouter>
      <LoginPage />
    </MemoryRouter>,
  )
}

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

describe('the server version on the login page', () => {
  it.each([
    ['signing in', 'anonymous'],
    ['creating the first administrator', 'setup'],
  ])('is shown when %s', async (_, status) => {
    open(status, { password: true, oauth: [], version: 'v1.2.3' })
    expect(await screen.findByText('Brokoli v1.2.3')).toBeTruthy()
  })

  it.each([undefined, ''])('leaves nothing behind when the server sends %j', async (version) => {
    const { container } = open('anonymous', { password: true, oauth: [], version })
    await screen.findByLabelText('Username')
    expect(container.querySelector('.bk-login-version')).toBeNull()
  })

  it('does not offer single sign-on while creating the first administrator', async () => {
    open('setup', { password: true, oauth: ['github'], version: 'v1.2.3' })
    await screen.findByText('Brokoli v1.2.3')
    expect(screen.queryByText('Continue with GitHub')).toBeNull()
  })
})
