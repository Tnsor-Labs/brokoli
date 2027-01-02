import { expect, it } from 'vitest'
import { STEPS } from '.'

it('has each type once', () => {
  const types = STEPS.map((s) => s.type)
  expect(types).toEqual([...new Set(types)])
})

it('can set up every step that the library offers', () => {
  expect(STEPS.filter((s) => s.group && !s.Form).map((s) => s.type)).toEqual([])
})

it('says nothing about a step that is not set up', () => {
  // A join has a kind without being asked, and still says nothing before it has its keys.
  expect(STEPS.filter((s) => s.says?.({})).map((s) => s.type)).toEqual([])
})
