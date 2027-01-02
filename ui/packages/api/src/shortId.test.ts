import { describe, expect, it } from 'vitest'
import { shortId } from './shortId'

describe('the short name of a run', () => {
  it('tells apart two runs that started in the same minute', () => {
    const [a, b] = ['01a2d3f8-5456-7ef5-9ef4-06247ed9bf0e', '01a2d3f8-5448-7aa1-8c11-9d0e4f7a2b31']
    expect(shortId(a)).toBe('7ed9bf0e')
    expect(shortId(a)).not.toBe(shortId(b))
  })

  it('leaves an id that is short already', () => expect(shortId('run-1')).toBe('run-1'))
})
