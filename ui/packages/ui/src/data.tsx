import { cx } from './cx'

/** Longer text is cut in its cell, and whole when the pointer rests on it. */
const LONGEST = 160

function Value({ of: value }: { of: unknown }) {
  if (value === null || value === undefined) return <span className="bk-null">null</span>
  const text = typeof value === 'object' ? JSON.stringify(value) : String(value)
  return text.length > LONGEST ? <span title={text}>{text.slice(0, LONGEST)}...</span> : text
}

/** Rows of data as they are: numbered, with null told apart from empty text and numbers in line. */
export function RowsTable({ columns, rows }: { columns: string[]; rows: Record<string, unknown>[] }) {
  const numbers = new Set(columns.filter((c) => rows.some((r) => typeof r[c] === 'number') && rows.every((r) => r[c] == null || typeof r[c] === 'number')))
  const kind = (c: string) => cx(numbers.has(c) && 'is-num')
  return (
    <div className="bk-data-table">
      <table>
        <thead>
          <tr>
            <th>#</th>
            {columns.map((c) => (
              <th key={c} className={kind(c)}>
                {c}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((row, i) => (
            <tr key={i}>
              <td className="bk-muted">{i + 1}</td>
              {columns.map((c) => (
                <td key={c} className={kind(c)}>
                  <Value of={row[c]} />
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}
