import { describe, expect, it } from 'vitest'
import { firstLine, shorten } from './format'

describe('shorten', () => {
  it('leaves a text that fits', () => {
    expect(shorten('a table', 7)).toBe('a table')
  })
  it('does not cut a word in two', () => {
    expect(shorten('points at the wrong database', 20)).toBe('points at the...')
    expect(shorten('points at the wrong database', 16)).toBe('points at the...')
  })
  it('cuts a text without words where it must', () => {
    expect(shorten('x'.repeat(100), 80)).toBe(`${'x'.repeat(77)}...`)
    expect(shorten(`a ${'x'.repeat(100)}`, 80)).toHaveLength(80)
  })
})

it('takes the first line of a message', () => {
  expect(firstLine('boom\nstack')).toBe('boom')
  expect(firstLine(undefined)).toBe('')
})
