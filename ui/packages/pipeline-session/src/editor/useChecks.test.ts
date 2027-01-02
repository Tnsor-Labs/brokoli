import { expect, it } from 'vitest'
import { inWords } from './useChecks'

it('says what is missing in the words of the form', () => {
  expect(inWords("'path' is required for sink_file")).toBe('Path is missing')
  expect(inWords("'conn_id' is required for source_db")).toBe('Connection is missing')
  expect(inWords("'uri' or 'conn_id' is required for source_db")).toBe('Connection is missing')
  expect(inWords("'query' or 'table' is required for source_db")).toBe('Query or table is missing')
  expect(inWords("'mode' must be append or overwrite")).toBe("'mode' must be append or overwrite")
})
