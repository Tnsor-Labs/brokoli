// @vitest-environment jsdom
import { render } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { AppShell } from './layout'

afterEach(() => vi.restoreAllMocks())

it('shows the current page in the menu, once for each page', () => {
  const went: string[] = []
  Element.prototype.scrollIntoView = vi.fn(function (this: Element) {
    went.push(this.textContent ?? '')
  })
  const app = (page: string, text = '') => (
    <AppShell
      sidebar={['Home', 'Syncs'].map((p) => (
        <a key={p} href="#" aria-current={p === page ? 'page' : undefined}>
          {p}
        </a>
      ))}
    >
      {text}
    </AppShell>
  )
  const { rerender } = render(app('Home'))
  rerender(app('Home', 'a run ended'))
  expect(went).toEqual(['Home'])
  rerender(app('Syncs'))
  expect(went).toEqual(['Home', 'Syncs'])
})
