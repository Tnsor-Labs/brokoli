// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { CopyButton } from './copy'
import { ToastProvider } from './feedback'

const clipboard = (value: unknown) =>
  Object.defineProperty(navigator, 'clipboard', { value, configurable: true })
const show = (button: React.ReactNode) => render(<ToastProvider>{button}</ToastProvider>)

afterEach(() => {
  cleanup()
  clipboard(undefined)
})

it('copies the text and says so for a moment', async () => {
  vi.useFakeTimers()
  const writeText = vi.fn(async () => {})
  clipboard({ writeText })
  show(<CopyButton text={() => 'one two'} label="Copy the log" />)
  await act(async () => void fireEvent.click(screen.getByRole('button', { name: 'Copy the log' })))
  expect(writeText).toHaveBeenCalledWith('one two')
  expect(screen.getByRole('button', { name: 'Copied' })).toBeTruthy()
  act(() => void vi.advanceTimersByTime(1500))
  expect(screen.getByRole('button', { name: 'Copy the log' })).toBeTruthy()
  vi.useRealTimers()
})

it('copies on a server without https, where the browser has no clipboard', async () => {
  let copied = ''
  document.execCommand = () => {
    copied = (document.activeElement as HTMLTextAreaElement).value
    return true
  }
  show(
    <CopyButton text="the address" label="Copy the address">
      Copy
    </CopyButton>,
  )
  await act(
    async () => void fireEvent.click(screen.getByRole('button', { name: 'Copy the address' })),
  )
  expect(copied).toBe('the address')
  expect(document.querySelector('textarea')).toBeNull()
})

it('says when it could not copy', async () => {
  clipboard({ writeText: () => Promise.reject(new Error('Not allowed.')) })
  show(<CopyButton text="x" label="Copy it" />)
  await act(async () => void fireEvent.click(screen.getByRole('button', { name: 'Copy it' })))
  expect(screen.getByText('Could not copy')).toBeTruthy()
  expect(screen.getByRole('button', { name: 'Copy it' })).toBeTruthy()
})
