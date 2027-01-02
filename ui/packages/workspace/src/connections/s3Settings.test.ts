import { expect, it } from 'vitest'
import { s3Extra, s3Problem } from './s3Settings'

const none = { endpoint: '', pathStyle: false }

it('leaves the stored settings alone when none are entered', () => {
  expect(s3Extra('', none)).toBeUndefined()
  expect(s3Extra('  ', none)).toBeUndefined()
  expect(s3Problem('', none, true)).toBeUndefined()
})

it('keeps what was typed, and puts the fields on top', () => {
  const typed = '{"bucket":"b","endpoint":"http://typed","use_path_style":true}'
  expect(JSON.parse(s3Extra(typed, none)!)).toEqual({
    bucket: 'b',
    endpoint: 'http://typed',
    use_path_style: true,
  })
  expect(
    JSON.parse(s3Extra(typed, { endpoint: ' http://field ', pathStyle: false })!).endpoint,
  ).toBe('http://field')
  expect(JSON.parse(s3Extra('', { endpoint: 'http://field', pathStyle: true })!)).toEqual({
    endpoint: 'http://field',
    use_path_style: true,
  })
})

it('does not let one field replace the bucket and keys that are stored', () => {
  expect(s3Problem('', { endpoint: 'http://field', pathStyle: false }, true)).toMatch(
    /replaced as a whole/,
  )
  expect(s3Problem('', { endpoint: '', pathStyle: true }, true)).toMatch(/replaced as a whole/)
  expect(
    s3Problem('{"bucket":"b"}', { endpoint: 'http://field', pathStyle: true }, true),
  ).toBeUndefined()
  expect(s3Problem('', { endpoint: 'http://field', pathStyle: true }, false)).toBeUndefined()
})
