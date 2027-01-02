// @vitest-environment jsdom
import { useState } from 'react'
import { afterEach, expect, it } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { RadioCards } from './form'
import { RunBars } from './runBars'
import { ScheduleEcho } from './schedule'

afterEach(cleanup)

it('chooses a card, and says why one cannot be chosen', () => {
  function Cards() {
    const [value, setValue] = useState('a')
    return (
      <RadioCards
        label="Mode"
        value={value}
        onChange={setValue}
        options={[
          { value: 'a', title: 'First', text: 'One' },
          { value: 'b', title: 'Second', text: 'Two' },
          { value: 'c', title: 'Third', text: 'Three', blocked: 'Not with this source' },
        ]}
      />
    )
  }
  render(<Cards />)
  const second = screen.getByRole('radio', { name: 'Second' }) as HTMLInputElement
  fireEvent.click(second)
  expect(second.checked).toBe(true)
  const third = screen.getByRole('radio', { name: 'Third' }) as HTMLInputElement
  expect(third.disabled).toBe(true)
  expect(document.getElementById(third.getAttribute('aria-describedby')!)?.textContent).toBe('Not with this source')
  expect(screen.queryByText('Three')).toBeNull()
})

it('has a bar for each run and an outline for each that is missing', () => {
  const { container } = render(<RunBars statuses={['failed', 'success']} slots={4} />)
  expect(screen.getByRole('img').getAttribute('aria-label')).toBe('Last 2 runs, newest first: Failed, Succeeded')
  expect([...container.querySelectorAll('i')].map((i) => i.className)).toEqual(['bk-tone-danger', 'bk-tone-success', 'is-empty', 'is-empty'])
})

it('says a schedule in words, and offers what was probably meant', () => {
  const taken: string[] = []
  const { rerender } = render(<ScheduleEcho said={{ valid: true, cron: '0 9 * * *', description: 'Every day at 9:00', timezone: 'UTC', next: [] }} />)
  expect(screen.getByText(/Every day at 9:00/)).toBeTruthy()
  rerender(<ScheduleEcho said={{ valid: false, error: 'no such day', suggestion: 'every monday' }} onSuggestion={(t) => taken.push(t)} />)
  fireEvent.click(screen.getByRole('button', { name: 'Use "every monday"' }))
  expect(taken).toEqual(['every monday'])
})
