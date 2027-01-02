// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { act, cleanup, renderHook } from '@testing-library/react'
import { useFolded } from './useFolded'

const width = (px: number) =>
  vi.stubGlobal('matchMedia', (q: string) => ({
    matches: px <= Number(/(\d+)px/.exec(q)![1]),
    addEventListener() {},
    removeEventListener() {},
  }))

afterEach(() => {
  cleanup()
  localStorage.clear()
  vi.unstubAllGlobals()
})

it('keeps what a person chose', () => {
  width(1400)
  const menu = renderHook(() => useFolded(false))
  expect(menu.result.current.folded).toBe(false)
  act(() => menu.result.current.toggle())
  expect(renderHook(() => useFolded(false)).result.current.folded).toBe(true)
})

it('folds for a page that needs the width, and opens there only for now', () => {
  width(1400)
  const menu = renderHook(({ page }) => useFolded(page), { initialProps: { page: true } })
  expect(menu.result.current.folded).toBe(true)
  act(() => menu.result.current.toggle())
  expect(menu.result.current.folded).toBe(false)
  menu.rerender({ page: false })
  menu.rerender({ page: true })
  expect(menu.result.current.folded).toBe(true)
  expect(localStorage.getItem('brokoli-sidebar')).toBeNull()
})

it('is folded in a narrow window and never on a phone', () => {
  width(800)
  expect(renderHook(() => useFolded(false)).result.current).toMatchObject({
    folded: true,
    canToggle: false,
  })
  width(390)
  expect(renderHook(() => useFolded(true)).result.current).toMatchObject({
    folded: false,
    canToggle: false,
  })
})
