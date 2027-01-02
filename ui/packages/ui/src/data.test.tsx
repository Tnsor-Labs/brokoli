// @vitest-environment jsdom
import { afterEach, expect, it } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import { RowsTable } from './data'

afterEach(cleanup)

it('tells null from empty text, writes objects out and keeps long text within reach', () => {
  const long = 'x'.repeat(200)
  render(<RowsTable columns={['a', 'b', 'c', 'd']} rows={[{ a: null, b: '', c: { k: [1] }, d: long }]} />)
  const cells = screen.getAllByRole('cell').map((c) => c.textContent)
  expect(cells).toEqual(['1', 'null', '', '{"k":[1]}', `${'x'.repeat(160)}...`])
  expect(screen.getByTitle(long)).toBeTruthy()
})

it('lines up a column of numbers, also with gaps, and not one that is mixed or empty', () => {
  render(<RowsTable columns={['sum', 'mixed', 'none']} rows={[{ sum: 1, mixed: 1, none: null }, { sum: null, mixed: 'x', none: null }]} />)
  const right = screen.getAllByRole('columnheader').filter((h) => h.className.includes('is-num'))
  expect(right.map((h) => h.textContent)).toEqual(['sum'])
})
