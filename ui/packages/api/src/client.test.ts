import { describe, expect, it } from 'vitest'
import { buildUrl } from './client'

describe('buildUrl', () => {
  it('sends a list as one parameter for each value, and nothing for what is not there', () => {
    const url = buildUrl('/p?days=30', {
      id: ['a b', 'c'],
      none: [],
      q: '',
      page: 0,
      tag: undefined,
    })
    expect(url.split('/p')[1]).toBe('?days=30&id=a%20b&id=c&page=0')
  })
})
