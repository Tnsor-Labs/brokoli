// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react'
import { afterEach, expect, it } from 'vitest'
import * as ui from '@brokoli/ui'
import { App } from './App'
import { SECTIONS } from './sections'

afterEach(cleanup)

// A component draws something; what is written in capitals only is data.
const components = Object.entries(ui)
  .filter(
    ([name, what]) =>
      /^[A-Z][a-z]/.test(name) &&
      (typeof what === 'function' ||
        (typeof what === 'object' && what !== null && '$$typeof' in what)),
  )
  .map(([name]) => name)

it('shows every shared component', () => {
  const shown = new Set(SECTIONS.flatMap((s) => s.entries.flatMap((e) => e.of)))
  expect(components.length).toBeGreaterThan(30)
  expect(components.filter((name) => !shown.has(name))).toEqual([])
  expect([...shown].filter((name) => !components.includes(name))).toEqual([])
})

it('draws each of them, with a rule for its use', () => {
  render(<App />)
  for (const s of SECTIONS) {
    expect(screen.getByRole('heading', { level: 2, name: s.title })).toBeTruthy()
    for (const e of s.entries) expect(e.use.length, e.of.join()).toBeGreaterThan(20)
  }
}, 20_000)
