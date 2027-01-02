import { Skeleton } from '@brokoli/ui'

/** Rows the size of what comes, so nothing moves when it is there. */
export function Waiting({ rows = 6, label }: { rows?: number; label: string }) {
  return (
    <div className="rn-waiting" role="status" aria-label={label}>
      {Array.from({ length: rows }, (_, i) => (
        <Skeleton key={i} height={14} width={`${90 - ((i * 23) % 50)}%`} />
      ))}
    </div>
  )
}
