import { expect, it } from 'vitest'
import { columnChanges, sameData, sinceThen, stepFacts } from './facts'

const fact = (row_count: number, digest = '', columns = ['id', 'total']) => ({
  row_count,
  digest,
  columns,
  format: 'arrow-ipc',
})

it('does not call data the same when nobody can know', () => {
  expect(sameData(fact(3, 'sha256:a'), fact(3, 'sha256:a'))).toBe(true)
  expect(sameData(fact(3, 'sha256:a'), fact(3, 'sha256:b'))).toBe(false)
  expect(sameData(fact(3), fact(3))).toBeNull()
  expect(sameData(fact(3, 'sha256:a'), { ...fact(3, 'sha256:a'), format: 'ndjson' })).toBeNull()
})

it('says what changed since another run', () => {
  expect(sinceThen(fact(3, 'sha256:a'), undefined)).toBe('')
  expect(sinceThen(fact(3, 'sha256:a'), fact(3, 'sha256:a'))).toBe('The same data')
  expect(sinceThen(fact(3, 'sha256:a'), fact(3, 'sha256:b'))).toBe('As many rows, other values')
  expect(sinceThen(fact(3), fact(3))).toBe('As many rows')
  expect(sinceThen(fact(3, 'sha256:a', ['id', 'country']), fact(4, 'sha256:b'))).toBe(
    '1 fewer row; new: country; gone: total',
  )
})

it('reads the outputs of a step with one, with several and with none', () => {
  const base = { run_id: 'r', node_id: 'n', recorded_at: '' }
  expect(stepFacts({ ...base, output: fact(1) }).made).toHaveLength(1)
  expect(stepFacts({ ...base, outputs: [fact(1), fact(2)] }).made).toHaveLength(2)
  expect(stepFacts({ ...base, inputs: [fact(1)] })).toMatchObject({ made: [], read: [fact(1)] })
  expect(columnChanges(stepFacts({ ...base, inputs: [fact(1)] }))).toBeNull()
  expect(
    columnChanges(stepFacts({ ...base, inputs: [fact(1)], output: fact(1, '', ['id', 'vat']) })),
  ).toEqual({ added: ['vat'], dropped: ['total'] })
})
