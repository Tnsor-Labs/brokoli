import { expect, it } from 'vitest'
import { copiedNote } from './copied'

it('says that a copy is off, and nothing about one that is on', () => {
  expect(copiedNote({ enabled: false })).toMatch(/^It is off/)
  expect(copiedNote({ enabled: true })).toBeUndefined()
})
