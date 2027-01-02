import { Skeleton } from './primitives'

const times = (n: number) => Array.from({ length: n }, (_, i) => i)
// Widths that differ, as words do, and are the same each time.
const width = (i: number, most: number) => `${most - ((i * 23) % 50)}%`

/** Lines of text that are on their way. */
export function LoadingLines({ rows = 6, label }: { rows?: number; label: string }) {
  return (
    <div className="bk-loading-lines" role="status" aria-label={label}>
      {times(rows).map((i) => (
        <Skeleton key={i} height={14} width={width(i, 90)} />
      ))}
    </div>
  )
}

/** A table that is on its way: its head, and rows with the columns of what comes. */
export function LoadingTable({
  label,
  columns = [3, 1, 1, 1],
  rows = 5,
}: {
  label: string
  /** How wide the columns are, next to each other. */
  columns?: number[]
  rows?: number
}) {
  const style = { gridTemplateColumns: columns.map((c) => `minmax(0, ${c}fr)`).join(' ') }
  return (
    <div className="bk-table-wrap bk-loading-table" role="status" aria-label={label}>
      {times(rows + 1).map((row) => (
        <div key={row} style={style}>
          {columns.map((_, col) => (
            <Skeleton key={col} height={row ? 14 : 10} width={row ? width(row + col * 2, col ? 80 : 90) : '40%'} />
          ))}
        </div>
      ))}
    </div>
  )
}
