import { describe, expect, it } from 'vitest'
import type { DatasetSchema } from './document'
import { expressionType, unknownNames } from './expression'

const schema: DatasetSchema = {
  contract: 'brokoli.dataset-schema/v1',
  columns: [
    { name: 'quantity', type: { kind: 'int64' } },
    { name: 'price', type: { kind: 'decimal', precision: 12, scale: 2 } },
    { name: 'unit-price', type: { kind: 'float64' } },
    { name: 'label', type: { kind: 'string' } },
  ],
  additional_columns: 'closed',
}

describe('the type of an add_column expression', () => {
  it.each([
    ['price * price', 'float64'],
    ['quantity - 1', 'float64'],
    ['unit-price * 2', 'float64'],
    ['round(price * quantity, 2)', 'float64'],
    ['length(label)', 'int64'],
    ['length(label) + 1', 'float64'],
    ['(price)', 'decimal'],
    ['quantity > 1 and price < 5', 'boolean'],
    ['not (label = "a")', 'boolean'],
    ["label + ' - ' + quantity", 'string'],
    ["upper(label) + '(' + quantity + ')'", 'string'],
    ['quantity + quantity', 'string'],
    ['label', 'string'],
    ['42', 'string'],
    ["'quoted'", 'string'],
    ['manual_import', 'string'],
    ["if(quantity > 1, 'many', 'one')", 'unknown'],
  ])('%s gives %s', (expression, kind) => {
    expect(expressionType(expression, schema)?.kind).toBe(kind)
  })
  it('says nothing about an empty one', () => {
    expect(expressionType(' ', schema)).toBeUndefined()
  })
})

describe('unknown names in an expression', () => {
  it.each([
    ["if(quantity > 1, 'two words', upper(label))", []],
    ['unit-price * quantty', ['quantty']],
    ['sqrt(price)', ['sqrt']],
    ['quantity > 1 AND label = null', []],
    ['manual_import', []],
  ])('%s', (expression, names) => {
    expect(unknownNames(expression, schema)).toEqual(names)
  })
})
