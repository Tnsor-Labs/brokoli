// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { LoadError } from './feedback'

afterEach(cleanup)

const answered = (status: number, message: string) => Object.assign(new Error(message), { status })

it('says what could not be loaded and tries again', () => {
  const retry = vi.fn()
  render(<LoadError what="The log" error={answered(500, 'The database is away.')} onRetry={retry} />)
  expect(screen.getByText('The log could not be loaded')).toBeTruthy()
  expect(screen.getByText('The database is away.')).toBeTruthy()
  fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
  expect(retry).toHaveBeenCalledOnce()
})

it('does not offer to try again what the reader may not see', () => {
  const { rerender } = render(<LoadError what="The log" error={answered(403, 'Needs runs.view.')} onRetry={() => {}} />)
  expect(screen.getByText('You cannot view the log')).toBeTruthy()
  expect(screen.getByText(/Needs runs.view/)).toBeTruthy()
  expect(screen.queryByRole('button')).toBeNull()
  rerender(<LoadError what="SLA breaches" error={answered(403, 'No.')} onRetry={() => {}} />)
  expect(screen.getByText('You cannot view SLA breaches')).toBeTruthy()
})

it('says what still works', () => {
  const { rerender } = render(
    <LoadError what="The catalog" error={answered(500, 'No answer.')} onRetry={() => {}}>
      You can still install from a file.
    </LoadError>,
  )
  expect(screen.getByText('You can still install from a file.')).toBeTruthy()
  rerender(
    <LoadError what="The catalog" error={answered(403, 'No.')} onRetry={() => {}}>
      You can still install from a file.
    </LoadError>,
  )
  expect(screen.getByText('You can still install from a file.')).toBeTruthy()
})
